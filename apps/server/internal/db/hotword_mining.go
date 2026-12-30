package db

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	HotwordSuggestionStatusPending  = "pending"
	HotwordSuggestionStatusAccepted = "accepted"
	HotwordSuggestionStatusIgnored  = "ignored"

	MinHotwordSuggestionRunes           = 2
	MaxHotwordSuggestionRunes           = 16
	maxHotwordSuggestionFromRunes       = 24
	maxHotwordSuggestionVariants        = 8
	DefaultHotwordSuggestionMinSessions = 2
	DefaultHotwordSuggestionsLimit      = 50
)

var (
	speakerLabelPattern = regexp.MustCompile(`^(?:c\d+_)?spk_\d+$`)
	zhStopwords         = map[string]struct{}{
		"我们": {}, "你们": {}, "他们": {}, "她们": {}, "它们": {},
		"这个": {}, "那个": {}, "这些": {}, "那些": {}, "这里": {}, "那里": {},
		"就是": {}, "因为": {}, "所以": {}, "但是": {}, "如果": {}, "然后": {},
		"没有": {}, "可以": {}, "已经": {}, "还是": {}, "不是": {}, "什么": {},
		"怎么": {}, "一下": {}, "一个": {}, "一些": {}, "大家": {}, "现在": {},
		"今天": {}, "明天": {}, "昨天": {}, "觉得": {}, "知道": {}, "应该": {},
		"需要": {}, "问题": {}, "东西": {}, "时候": {}, "其实": {}, "可能": {},
		"比较": {}, "非常": {}, "或者": {}, "而且": {}, "不过": {}, "虽然": {},
		"比如": {}, "这样": {}, "那样": {}, "自己": {}, "一样": {}, "一起": {},
		"一直": {}, "一定": {}, "一般": {}, "开始": {}, "完成": {}, "继续": {},
		"一下儿": {}, "的话": {}, "这边": {}, "那边": {}, "一下吧": {}, "好的": {},
		"是的": {}, "对的": {}, "嗯嗯": {}, "啊啊": {}, "哈哈": {}, "呵呵": {},
	}
	enStopwords = map[string]struct{}{
		"the": {}, "and": {}, "for": {}, "that": {}, "this": {}, "with": {},
		"from": {}, "have": {}, "been": {}, "were": {}, "they": {}, "them": {},
		"their": {}, "there": {}, "what": {}, "when": {}, "where": {}, "which": {},
		"about": {}, "would": {}, "could": {}, "should": {}, "just": {}, "also": {},
		"very": {}, "more": {}, "some": {}, "into": {}, "only": {}, "then": {},
		"than": {}, "your": {}, "will": {}, "here": {}, "well": {}, "like": {},
		"yeah": {}, "okay": {}, "hello": {}, "thanks": {}, "thank": {}, "please": {},
		"are": {}, "was": {}, "but": {}, "not": {}, "you": {}, "all": {},
		"can": {}, "had": {}, "her": {}, "one": {}, "our": {}, "out": {},
		"has": {}, "his": {}, "how": {}, "its": {}, "may": {}, "new": {},
		"now": {}, "old": {}, "see": {}, "two": {}, "way": {}, "who": {},
		"did": {}, "get": {}, "let": {}, "put": {}, "say": {}, "she": {},
		"too": {}, "use": {}, "yes": {}, "ok": {}, "no": {}, "in": {},
		"on": {}, "at": {}, "to": {}, "of": {}, "is": {}, "it": {},
		"be": {}, "as": {}, "by": {}, "or": {}, "an": {}, "if": {},
		"so": {}, "up": {}, "do": {}, "we": {}, "he": {}, "me": {},
		"my": {}, "us": {},
	}
)

// CollapseHotwordWhitespace trims leading/trailing whitespace and collapses internal
// runs of spaces into a single ASCII space so Go and SQL always see the same canonical form.
func CollapseHotwordWhitespace(term string) string {
	trimmed := strings.TrimSpace(term)
	if trimmed == "" {
		return ""
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return ""
	}
	return strings.Join(fields, " ")
}

// NormalizeHotwordKey normalizes a candidate term for case-insensitive and whitespace-normalized deduplication.
func NormalizeHotwordKey(term string) string {
	return strings.ToLower(CollapseHotwordWhitespace(term))
}

// sqlNormHotwordExpr matches NormalizeHotwordKey in SQLite (normalizes full-width space U+3000
// and collapses up to 8 consecutive ASCII spaces) so legacy rows match canonical normalized_key values.
func sqlNormHotwordExpr(col string) string {
	return "REPLACE(REPLACE(REPLACE(REPLACE(LOWER(TRIM(" + col + ")), char(12288), ' '), '  ', ' '), '  ', ' '), '  ', ' ')"
}

// IsHotwordSuggestionCandidate validates whether a (from, to) replacement pair is a clean
// domain term/proper-noun candidate worth accumulating into hotword_suggestions.
// ponytail: fixed rune bounds (2..16) and curated stopword list; only expand if real-world noise slips through.
func IsHotwordSuggestionCandidate(from, to string) bool {
	if !utf8.ValidString(from) || !utf8.ValidString(to) {
		return false
	}
	cleanFrom := strings.TrimSpace(from)
	cleanTo := strings.TrimSpace(to)
	if cleanFrom == "" || cleanTo == "" || cleanFrom == cleanTo {
		return false
	}
	for _, r := range cleanFrom {
		if unicode.IsControl(r) {
			return false
		}
	}
	for _, r := range cleanTo {
		if unicode.IsControl(r) {
			return false
		}
	}
	toRunes := utf8.RuneCountInString(cleanTo)
	if toRunes < MinHotwordSuggestionRunes || toRunes > MaxHotwordSuggestionRunes {
		return false
	}
	fromRunes := utf8.RuneCountInString(cleanFrom)
	if fromRunes > maxHotwordSuggestionFromRunes {
		return false
	}
	if strings.ContainsAny(cleanTo, "。！？；，：!?;,\n\r\t") {
		return false
	}
	// Reject multi-word sentence fragments (allow up to 2 words like "Ogg Opus" or "Seed ASR").
	if len(strings.Fields(cleanTo)) > 2 {
		return false
	}
	lowerFrom := NormalizeHotwordKey(cleanFrom)
	if lowerFrom == "[hard speech]" || lowerFrom == "[unintelligible speech]" {
		return false
	}
	lowerTo := NormalizeHotwordKey(cleanTo)
	if lowerTo == "" || cleanTo == SelfSpeakerLabel || cleanTo == SelfDisplayName {
		return false
	}
	if lowerTo == "[hard speech]" || lowerTo == "[unintelligible speech]" || speakerLabelPattern.MatchString(lowerTo) {
		return false
	}
	if isPunctOrSymbolOnly(cleanTo) || isNumericOnly(cleanTo) {
		return false
	}
	if isStopwordTerm(lowerTo) {
		return false
	}
	return true
}

func isPunctOrSymbolOnly(s string) bool {
	hasLetterOrDigit := false
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasLetterOrDigit = true
			break
		}
	}
	return !hasLetterOrDigit
}

func isNumericOnly(s string) bool {
	const zhNumRunes = "零〇一二两三四五六七八九十百千万亿点第号"
	hasContent := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			continue
		}
		hasContent = true
		if unicode.IsDigit(r) || strings.ContainsRune(".,%+-:/", r) || strings.ContainsRune(zhNumRunes, r) {
			continue
		}
		return false
	}
	return hasContent
}

func isStopwordTerm(lowerNorm string) bool {
	if _, ok := zhStopwords[lowerNorm]; ok {
		return true
	}
	if _, ok := enStopwords[lowerNorm]; ok {
		return true
	}
	return false
}

type CorrectionGlossaryHit struct {
	From        string
	To          string
	Occurrences int
}

type HotwordSuggestion struct {
	Term            string   `json:"term"`
	NormalizedKey   string   `json:"normalized_key,omitempty"`
	FromTerms       []string `json:"from_terms"`
	SourceVariants  []string `json:"source_variants"`
	SessionCount    int      `json:"session_count"`
	Occurrences     int      `json:"occurrences"`
	OccurrenceCount int      `json:"occurrence_count"`
	Status          string   `json:"status,omitempty"`
	LastSeenAt      string   `json:"last_seen_at"`
	CreatedAt       string   `json:"created_at,omitempty"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
}

func (s *Store) RecordCorrectionGlossaryHits(ctx context.Context, sessionID string, hits []CorrectionGlossaryHit, now time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(hits) == 0 {
		return nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return RecordCorrectionGlossaryHitsTx(ctx, tx, sessionID, hits, nowStr)
	})
}

// RecordCorrectionGlossaryHitsTx idempotently records per-session replacement pairs and
// updates cross-session aggregates in hotword_suggestions.
func RecordCorrectionGlossaryHitsTx(ctx context.Context, tx *sql.Tx, sessionID string, hits []CorrectionGlossaryHit, nowStr string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || len(hits) == 0 {
		return nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}

	type pairKey struct {
		from string
		to   string
	}
	agg := make(map[pairKey]int, len(hits))
	affectedKeys := make(map[string]string)
	for _, h := range hits {
		if !IsHotwordSuggestionCandidate(h.From, h.To) {
			continue
		}
		from := CollapseHotwordWhitespace(h.From)
		to := CollapseHotwordWhitespace(h.To)
		if from == "" || to == "" || from == to {
			continue
		}
		cnt := max(1, h.Occurrences)
		agg[pairKey{from: from, to: to}] += cnt
		normKey := NormalizeHotwordKey(to)
		if prev, ok := affectedKeys[normKey]; !ok || preferHotwordCasing(to, prev) {
			affectedKeys[normKey] = to
		}
	}
	if len(agg) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO correction_glossary_hits (session_id, from_term, to_term, occurrences, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (session_id, from_term, to_term) DO UPDATE SET
			occurrences = MAX(correction_glossary_hits.occurrences, excluded.occurrences),
			created_at = excluded.created_at
	`)
	if err != nil {
		return fmt.Errorf("prepare record correction glossary hit: %w", err)
	}
	defer stmt.Close()

	for k, cnt := range agg {
		if _, err := stmt.ExecContext(ctx, sessionID, k.from, k.to, cnt, nowStr); err != nil {
			return fmt.Errorf("record correction glossary hit (%s -> %s): %w", k.from, k.to, err)
		}
	}

	for normKey, preferredTerm := range affectedKeys {
		if err := syncHotwordSuggestionTx(ctx, tx, normKey, preferredTerm, nowStr); err != nil {
			return err
		}
	}
	return nil
}

func preferHotwordCasing(candidate, current string) bool {
	if current == "" {
		return true
	}
	candUpper := hasUpperASCII(candidate)
	curUpper := hasUpperASCII(current)
	return candUpper && !curUpper
}

func hasUpperASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 'A' && s[i] <= 'Z' {
			return true
		}
	}
	return false
}

func syncHotwordSuggestionTx(ctx context.Context, tx *sql.Tx, normKey, preferredTerm, nowStr string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT session_id, from_term, to_term, occurrences, created_at
		FROM correction_glossary_hits
		WHERE `+sqlNormHotwordExpr("to_term")+` = ?
		ORDER BY created_at DESC
	`, normKey)
	if err != nil {
		return fmt.Errorf("query glossary hits for suggestion %q: %w", normKey, err)
	}

	sessions := make(map[string]struct{})
	variantHits := make(map[string]int)
	canonicalTerm := preferredTerm
	var earliestAt, latestAt string
	for rows.Next() {
		var (
			sessID, fromTerm, toTerm, createdAt string
			occ                                 int
		)
		if err := rows.Scan(&sessID, &fromTerm, &toTerm, &occ, &createdAt); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan glossary hit for suggestion %q: %w", normKey, err)
		}
		if NormalizeHotwordKey(toTerm) != normKey {
			continue
		}
		sessions[sessID] = struct{}{}
		variantHits[strings.TrimSpace(fromTerm)] += max(1, occ)
		if preferHotwordCasing(strings.TrimSpace(toTerm), canonicalTerm) {
			canonicalTerm = strings.TrimSpace(toTerm)
		}
		if earliestAt == "" || createdAt < earliestAt {
			earliestAt = createdAt
		}
		if createdAt > latestAt {
			latestAt = createdAt
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(sessions) == 0 {
		return nil
	}
	if canonicalTerm == "" {
		canonicalTerm = normKey
	}
	if earliestAt == "" {
		earliestAt = nowStr
	}
	if latestAt == "" {
		latestAt = nowStr
	}

	type variantCount struct {
		term  string
		count int
	}
	variantsList := make([]variantCount, 0, len(variantHits))
	for v, c := range variantHits {
		if v != "" {
			variantsList = append(variantsList, variantCount{term: v, count: c})
		}
	}
	slices.SortFunc(variantsList, func(a, b variantCount) int {
		if a.count != b.count {
			if b.count > a.count {
				return 1
			}
			return -1
		}
		return strings.Compare(a.term, b.term)
	})
	if len(variantsList) > maxHotwordSuggestionVariants {
		variantsList = variantsList[:maxHotwordSuggestionVariants]
	}
	variants := make([]string, len(variantsList))
	for i, vc := range variantsList {
		variants[i] = vc.term
	}
	variantsJSON, err := json.Marshal(variants)
	if err != nil {
		return fmt.Errorf("marshal source_variants for %q: %w", normKey, err)
	}

	var inHotwords bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM hotwords WHERE `+sqlNormHotwordExpr("term")+` = ?)
	`, normKey).Scan(&inHotwords); err != nil {
		return fmt.Errorf("check hotwords existence for %q: %w", normKey, err)
	}
	var isDismissed bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM dismissed_hotword_suggestions WHERE `+sqlNormHotwordExpr("term")+` = ?)
	`, normKey).Scan(&isDismissed); err != nil {
		return fmt.Errorf("check dismissed suggestion for %q: %w", normKey, err)
	}

	initialStatus := HotwordSuggestionStatusPending
	switch {
	case inHotwords:
		initialStatus = HotwordSuggestionStatusAccepted
	case isDismissed:
		initialStatus = HotwordSuggestionStatusIgnored
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO hotword_suggestions (
			normalized_key, term, source_variants_json, occurrence_count, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (normalized_key) DO UPDATE SET
			term = CASE
				WHEN hotword_suggestions.status = 'pending' THEN excluded.term
				ELSE hotword_suggestions.term
			END,
			source_variants_json = excluded.source_variants_json,
			occurrence_count = excluded.occurrence_count,
			status = CASE
				WHEN hotword_suggestions.status = 'ignored' THEN 'ignored'
				WHEN hotword_suggestions.status = 'accepted' OR excluded.status = 'accepted' THEN 'accepted'
				WHEN excluded.status = 'ignored' THEN 'ignored'
				ELSE 'pending'
			END,
			updated_at = excluded.updated_at
	`, normKey, canonicalTerm, string(variantsJSON), len(sessions), initialStatus, earliestAt, latestAt); err != nil {
		return fmt.Errorf("upsert hotword_suggestions %q: %w", normKey, err)
	}
	return nil
}

func markHotwordSuggestionsAcceptedTx(ctx context.Context, tx *sql.Tx, terms []string, nowStr string) error {
	if len(terms) == 0 {
		return nil
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}
	for _, term := range terms {
		normKey := NormalizeHotwordKey(term)
		if normKey == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE hotword_suggestions
			SET status = 'accepted', term = ?, updated_at = ?
			WHERE normalized_key = ?
		`, CollapseHotwordWhitespace(term), nowStr, normKey); err != nil {
			return fmt.Errorf("mark hotword suggestion accepted %q: %w", term, err)
		}
	}
	return nil
}

func (s *Store) ListHotwordSuggestions(ctx context.Context, minSessions, limit int) ([]HotwordSuggestion, error) {
	if minSessions <= 0 {
		minSessions = DefaultHotwordSuggestionMinSessions
	}
	if limit <= 0 {
		limit = DefaultHotwordSuggestionsLimit
	}
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			hs.term,
			hs.normalized_key,
			hs.source_variants_json,
			hs.occurrence_count,
			COALESCE((
				SELECT SUM(g.occurrences)
				FROM correction_glossary_hits g
				WHERE `+sqlNormHotwordExpr("g.to_term")+` = hs.normalized_key
			), hs.occurrence_count) AS total_occurrences,
			hs.status,
			hs.created_at,
			hs.updated_at
		FROM hotword_suggestions hs
		WHERE hs.status = 'pending'
		  AND hs.occurrence_count >= ?
		  AND NOT EXISTS (SELECT 1 FROM hotwords h WHERE `+sqlNormHotwordExpr("h.term")+` = hs.normalized_key)
		  AND NOT EXISTS (SELECT 1 FROM dismissed_hotword_suggestions d WHERE `+sqlNormHotwordExpr("d.term")+` = hs.normalized_key)
		ORDER BY hs.occurrence_count DESC, total_occurrences DESC, hs.updated_at DESC, hs.term ASC
		LIMIT ?
	`, minSessions, limit)
	if err != nil {
		return nil, fmt.Errorf("list hotword suggestions: %w", err)
	}
	defer rows.Close()

	out := []HotwordSuggestion{}
	for rows.Next() {
		var (
			item         HotwordSuggestion
			variantsJSON string
		)
		if err := rows.Scan(
			&item.Term,
			&item.NormalizedKey,
			&variantsJSON,
			&item.OccurrenceCount,
			&item.Occurrences,
			&item.Status,
			&item.CreatedAt,
			&item.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan hotword suggestion: %w", err)
		}
		var variants []string
		if strings.TrimSpace(variantsJSON) != "" {
			_ = json.Unmarshal([]byte(variantsJSON), &variants)
		}
		if variants == nil {
			variants = []string{}
		}
		item.SourceVariants = variants
		item.FromTerms = slices.Clone(variants)
		item.SessionCount = item.OccurrenceCount
		if item.Occurrences < item.OccurrenceCount {
			item.Occurrences = item.OccurrenceCount
		}
		item.LastSeenAt = item.UpdatedAt
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hotword suggestions: %w", err)
	}
	return out, nil
}

// AcceptHotwordSuggestion adds the suggested term to the personal hotwords table (deduplicated)
// and marks the suggestion as accepted so it no longer appears in the pending list.
func (s *Store) AcceptHotwordSuggestion(ctx context.Context, term string, now time.Time) (int, []Hotword, error) {
	cleaned, err := normalizeAndValidateHotwords([]string{term})
	if err != nil {
		return 0, nil, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)
	canonical := cleaned[0]
	normKey := NormalizeHotwordKey(canonical)

	var (
		added int
		items []Hotword
	)
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		// Check case- and whitespace-insensitive duplicate in hotwords so "Ogg  Opus" / "ogg opus" do not duplicate.
		var existingTerm string
		checkErr := tx.QueryRowContext(ctx, `
			SELECT term FROM hotwords WHERE `+sqlNormHotwordExpr("term")+` = ? LIMIT 1
		`, normKey).Scan(&existingTerm)
		if checkErr != nil && checkErr != sql.ErrNoRows {
			return fmt.Errorf("check existing hotword %q: %w", canonical, checkErr)
		}
		if checkErr == sql.ErrNoRows {
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO hotwords (term, created_at) VALUES (?, ?)`, canonical, nowStr)
			if err != nil {
				return fmt.Errorf("insert accepted hotword %q: %w", canonical, err)
			}
			n, _ := res.RowsAffected()
			added = int(n)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM dismissed_hotword_suggestions WHERE `+sqlNormHotwordExpr("term")+` = ?`, normKey); err != nil {
			return fmt.Errorf("clear dismissed suggestion on accept %q: %w", canonical, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO hotword_suggestions (
				normalized_key, term, source_variants_json, occurrence_count, status, created_at, updated_at
			) VALUES (?, ?, '[]', 0, 'accepted', ?, ?)
			ON CONFLICT (normalized_key) DO UPDATE SET
				status = 'accepted',
				updated_at = excluded.updated_at
		`, normKey, canonical, nowStr, nowStr); err != nil {
			return fmt.Errorf("mark hotword suggestion accepted %q: %w", canonical, err)
		}
		items, err = listHotwordsQuery(ctx, tx)
		if err != nil {
			return err
		}
		if added > 0 && len(items) > MaxHotwordsCount {
			return &ValidationError{
				Msg: fmt.Sprintf("hotwords limit exceeded: max %d hotwords allowed (got %d)", MaxHotwordsCount, len(items)),
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return added, items, nil
}

// IgnoreHotwordSuggestion marks a suggested hotword as ignored so it will never be suggested again.
func (s *Store) IgnoreHotwordSuggestion(ctx context.Context, term string, now time.Time) error {
	cleaned, err := normalizeAndValidateHotwords([]string{term})
	if err != nil {
		return err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now)
	canonical := cleaned[0]
	normKey := NormalizeHotwordKey(canonical)

	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO dismissed_hotword_suggestions (term, dismissed_at)
			VALUES (?, ?)
			ON CONFLICT (term) DO UPDATE SET dismissed_at = excluded.dismissed_at
		`, canonical, nowStr); err != nil {
			return fmt.Errorf("dismiss hotword suggestion %q: %w", canonical, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO hotword_suggestions (
				normalized_key, term, source_variants_json, occurrence_count, status, created_at, updated_at
			) VALUES (?, ?, '[]', 0, 'ignored', ?, ?)
			ON CONFLICT (normalized_key) DO UPDATE SET
				status = 'ignored',
				updated_at = excluded.updated_at
		`, normKey, canonical, nowStr, nowStr); err != nil {
			return fmt.Errorf("ignore hotword suggestion %q: %w", canonical, err)
		}
		return nil
	})
}

// DismissHotwordSuggestion is an alias for IgnoreHotwordSuggestion kept for API compatibility.
func (s *Store) DismissHotwordSuggestion(ctx context.Context, term string, now time.Time) error {
	return s.IgnoreHotwordSuggestion(ctx, term, now)
}

// migrateLegacyHotwordSuggestions backfills hotword_suggestions from pre-existing
// correction_glossary_hits and dismissed_hotword_suggestions tables on schema upgrade.
func migrateLegacyHotwordSuggestions(ctx context.Context, conn *sql.Conn) error {
	var existing int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM hotword_suggestions`).Scan(&existing); err != nil {
		return fmt.Errorf("count hotword_suggestions: %w", err)
	}
	if existing > 0 {
		return nil
	}

	rows, err := conn.QueryContext(ctx, `
		SELECT session_id, from_term, to_term, occurrences, created_at
		FROM correction_glossary_hits
		ORDER BY created_at DESC
	`)
	if err != nil {
		return fmt.Errorf("query legacy correction_glossary_hits: %w", err)
	}
	type aggEntry struct {
		term       string
		sessions   map[string]struct{}
		variants   map[string]int
		earliestAt string
		latestAt   string
	}
	byKey := make(map[string]*aggEntry)
	for rows.Next() {
		var (
			sessID, fromTerm, toTerm, createdAt string
			occ                                 int
		)
		if err := rows.Scan(&sessID, &fromTerm, &toTerm, &occ, &createdAt); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy correction_glossary_hit: %w", err)
		}
		if !IsHotwordSuggestionCandidate(fromTerm, toTerm) {
			continue
		}
		normKey := NormalizeHotwordKey(toTerm)
		ent := byKey[normKey]
		if ent == nil {
			ent = &aggEntry{
				term:       strings.TrimSpace(toTerm),
				sessions:   make(map[string]struct{}),
				variants:   make(map[string]int),
				earliestAt: createdAt,
				latestAt:   createdAt,
			}
			byKey[normKey] = ent
		}
		ent.sessions[sessID] = struct{}{}
		ent.variants[strings.TrimSpace(fromTerm)] += max(1, occ)
		if preferHotwordCasing(strings.TrimSpace(toTerm), ent.term) {
			ent.term = strings.TrimSpace(toTerm)
		}
		if createdAt < ent.earliestAt {
			ent.earliestAt = createdAt
		}
		if createdAt > ent.latestAt {
			ent.latestAt = createdAt
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}

	dismissed := make(map[string]string)
	dRows, err := conn.QueryContext(ctx, `SELECT term, dismissed_at FROM dismissed_hotword_suggestions`)
	if err != nil {
		return fmt.Errorf("query legacy dismissed_hotword_suggestions: %w", err)
	}
	for dRows.Next() {
		var term, dismissedAt string
		if err := dRows.Scan(&term, &dismissedAt); err != nil {
			_ = dRows.Close()
			return err
		}
		if normKey := NormalizeHotwordKey(term); normKey != "" {
			dismissed[normKey] = dismissedAt
		}
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return err
	}
	if err := dRows.Close(); err != nil {
		return err
	}

	hotwordSet := make(map[string]bool)
	hRows, err := conn.QueryContext(ctx, `SELECT term FROM hotwords`)
	if err != nil {
		return fmt.Errorf("query hotwords for migration: %w", err)
	}
	for hRows.Next() {
		var term string
		if err := hRows.Scan(&term); err != nil {
			_ = hRows.Close()
			return err
		}
		if normKey := NormalizeHotwordKey(term); normKey != "" {
			hotwordSet[normKey] = true
		}
	}
	if err := hRows.Err(); err != nil {
		_ = hRows.Close()
		return err
	}
	if err := hRows.Close(); err != nil {
		return err
	}

	for normKey, ent := range byKey {
		type vc struct {
			term  string
			count int
		}
		var list []vc
		for v, c := range ent.variants {
			list = append(list, vc{term: v, count: c})
		}
		slices.SortFunc(list, func(a, b vc) int {
			if a.count != b.count {
				if b.count > a.count {
					return 1
				}
				return -1
			}
			return strings.Compare(a.term, b.term)
		})
		if len(list) > maxHotwordSuggestionVariants {
			list = list[:maxHotwordSuggestionVariants]
		}
		variants := make([]string, len(list))
		for i, item := range list {
			variants[i] = item.term
		}
		vJSON, _ := json.Marshal(variants)
		status := HotwordSuggestionStatusPending
		if hotwordSet[normKey] {
			status = HotwordSuggestionStatusAccepted
		} else if _, ok := dismissed[normKey]; ok {
			status = HotwordSuggestionStatusIgnored
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT OR IGNORE INTO hotword_suggestions (
				normalized_key, term, source_variants_json, occurrence_count, status, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?)
		`, normKey, ent.term, string(vJSON), len(ent.sessions), status, ent.earliestAt, ent.latestAt); err != nil {
			return fmt.Errorf("backfill hotword_suggestions %q: %w", normKey, err)
		}
	}
	return nil
}
