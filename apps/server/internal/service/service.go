package service

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/search"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

const (
	DefaultSessionsLimit       = 20
	MaxSessionsLimit           = 100
	DefaultTranscriptPageRunes = 350
	MinTranscriptPageRunes     = 200
	MaxTranscriptPageRunes     = 500
	summaryPreviewMaxRunes     = 160
	maxTopTags                 = 20
)

var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("conflict")
)

type ValidationError struct {
	Msg string
}

func (e *ValidationError) Error() string {
	return e.Msg
}

func validationErrorf(format string, args ...any) error {
	return &ValidationError{Msg: fmt.Sprintf(format, args...)}
}

type Service struct {
	store    *db.Store
	ingest   *ingest.Service
	searcher *search.Searcher
	now      func() time.Time
}

func New(store *db.Store, ingestSvc *ingest.Service, embedder provider.EmbeddingProvider) (*Service, error) {
	if store == nil {
		return nil, errors.New("store is required")
	}
	return &Service{
		store:    store,
		ingest:   ingestSvc,
		searcher: search.NewSearcher(store, embedder),
		now:      func() time.Time { return time.Now().UTC() },
	}, nil
}

type SearchMemoriesInput struct {
	Query      string `json:"query" jsonschema:"Search query text in Chinese or English"`
	From       string `json:"from,omitempty" jsonschema:"Optional RFC 3339 start timestamp filter"`
	To         string `json:"to,omitempty" jsonschema:"Optional RFC 3339 end timestamp filter"`
	SourceType string `json:"source_type,omitempty" jsonschema:"Optional source type filter (desktop_macos, desktop_windows, offline_bean, phone_memo, phone_call, manual_import)"`
	SourceApp  string `json:"source_app,omitempty" jsonschema:"Optional meeting app filter (tencent_meeting, feishu, dingtalk, wechat, zoom, teams, browser, unknown)"`
	Speaker    string `json:"speaker,omitempty" jsonschema:"Optional speaker label or confirmed display name filter (supports '[我]' and '我')"`
	Limit      int    `json:"limit,omitzero" jsonschema:"Maximum results to return (default 10, max 100)"`
}

type SearchMemoriesOutput struct {
	Results []search.Hit `json:"results"`
	Total   int          `json:"total"`
}

func (s *Service) SearchMemories(ctx context.Context, in SearchMemoriesInput) (SearchMemoriesOutput, error) {
	hits, err := s.searcher.Search(ctx, search.Query{
		Query:      in.Query,
		From:       in.From,
		To:         in.To,
		SourceType: in.SourceType,
		SourceApp:  in.SourceApp,
		Speaker:    in.Speaker,
		Limit:      in.Limit,
	})
	if err != nil {
		if valErr, ok := errors.AsType[*search.ValidationError](err); ok {
			return SearchMemoriesOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return SearchMemoriesOutput{}, err
	}
	if hits == nil {
		hits = []search.Hit{}
	}
	return SearchMemoriesOutput{
		Results: hits,
		Total:   len(hits),
	}, nil
}

type ListSessionsInput struct {
	From       string `json:"from,omitempty" jsonschema:"Optional RFC 3339 start timestamp filter"`
	To         string `json:"to,omitempty" jsonschema:"Optional RFC 3339 end timestamp filter"`
	SourceType string `json:"source_type,omitempty" jsonschema:"Optional source type filter"`
	SourceApp  string `json:"source_app,omitempty" jsonschema:"Optional meeting app filter"`
	Tag        string `json:"tag,omitempty" jsonschema:"Optional tag filter"`
	Limit      int    `json:"limit,omitzero" jsonschema:"Maximum sessions per page (default 20, max 100)"`
	Cursor     string `json:"cursor,omitempty" jsonschema:"Opaque keyset pagination cursor from previous response"`
}

type SessionSummary struct {
	SessionID      string   `json:"session_id"`
	Title          string   `json:"title"`
	StartedAt      string   `json:"started_at"`
	EndedAt        string   `json:"ended_at"`
	DurationMs     int64    `json:"duration_ms"`
	SourceType     string   `json:"source_type"`
	SourceApp      string   `json:"source_app"`
	Status         string   `json:"status"`
	Tags           []string `json:"tags"`
	SummaryPreview string   `json:"summary_preview"`
}

type ListSessionsOutput struct {
	Sessions   []SessionSummary `json:"sessions"`
	NextCursor string           `json:"next_cursor,omitempty"`
	HasMore    bool             `json:"has_more"`
}

type sessionCursor struct {
	StartedAt string `json:"started_at"`
	ID        string `json:"id"`
}

func encodeSessionCursor(startedAt, id string) string {
	b, err := json.Marshal(sessionCursor{StartedAt: startedAt, ID: id})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeSessionCursor(raw string) (sessionCursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return sessionCursor{}, validationErrorf("invalid cursor encoding")
	}
	var cur sessionCursor
	if err := json.Unmarshal(decoded, &cur, json.RejectUnknownMembers(true)); err != nil {
		return sessionCursor{}, validationErrorf("invalid cursor payload")
	}
	if strings.TrimSpace(cur.StartedAt) == "" || strings.TrimSpace(cur.ID) == "" {
		return sessionCursor{}, validationErrorf("cursor missing required fields")
	}
	if _, err := time.Parse(time.RFC3339Nano, cur.StartedAt); err != nil {
		return sessionCursor{}, validationErrorf("cursor has invalid started_at")
	}
	return cur, nil
}

func (s *Service) ListSessions(ctx context.Context, in ListSessionsInput) (ListSessionsOutput, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = DefaultSessionsLimit
	}
	if limit > MaxSessionsLimit {
		limit = MaxSessionsLimit
	}

	var (
		sqlBuf   strings.Builder
		args     []any
		fromTime time.Time
		toTime   time.Time
		hasFrom  bool
		hasTo    bool
	)

	sqlBuf.WriteString(`
		SELECT id, title, started_at, ended_at, duration_ms, source_type, source_app, status, tags_json, summary
		FROM sessions
		WHERE 1 = 1
	`)

	if raw := strings.TrimSpace(in.From); raw != "" {
		t, err := parseTimestampArg("from", raw)
		if err != nil {
			return ListSessionsOutput{}, err
		}
		fromTime = t
		hasFrom = true
		sqlBuf.WriteString(` AND unixepoch(ended_at, 'subsec') >= unixepoch(?, 'subsec')`)
		args = append(args, db.FormatTimestamp(fromTime))
	}
	if raw := strings.TrimSpace(in.To); raw != "" {
		t, err := parseTimestampArg("to", raw)
		if err != nil {
			return ListSessionsOutput{}, err
		}
		toTime = t
		hasTo = true
		sqlBuf.WriteString(` AND unixepoch(started_at, 'subsec') <= unixepoch(?, 'subsec')`)
		args = append(args, db.FormatTimestamp(toTime))
	}
	if hasFrom && hasTo && fromTime.After(toTime) {
		return ListSessionsOutput{}, validationErrorf("from must be <= to")
	}
	if st := strings.TrimSpace(in.SourceType); st != "" {
		sqlBuf.WriteString(` AND source_type = ?`)
		args = append(args, st)
	}
	if app := strings.TrimSpace(in.SourceApp); app != "" {
		sqlBuf.WriteString(` AND source_app = ?`)
		args = append(args, app)
	}
	if tag := strings.TrimSpace(in.Tag); tag != "" {
		sqlBuf.WriteString(` AND EXISTS(SELECT 1 FROM json_each(tags_json) WHERE value = ?)`)
		args = append(args, tag)
	}
	if rawCur := strings.TrimSpace(in.Cursor); rawCur != "" {
		cur, err := decodeSessionCursor(rawCur)
		if err != nil {
			return ListSessionsOutput{}, err
		}
		sqlBuf.WriteString(` AND (unixepoch(started_at, 'subsec') < unixepoch(?, 'subsec') OR (unixepoch(started_at, 'subsec') = unixepoch(?, 'subsec') AND id < ?))`)
		args = append(args, cur.StartedAt, cur.StartedAt, cur.ID)
	}

	sqlBuf.WriteString(` ORDER BY unixepoch(started_at, 'subsec') DESC, id DESC LIMIT ?`)
	args = append(args, limit+1)

	rows, err := s.store.Reader().QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return ListSessionsOutput{}, fmt.Errorf("list sessions query: %w", err)
	}
	defer rows.Close()

	sessions := make([]SessionSummary, 0, min(limit, 32))
	for rows.Next() {
		var (
			item     SessionSummary
			tagsJSON string
			summary  string
		)
		if err := rows.Scan(
			&item.SessionID, &item.Title, &item.StartedAt, &item.EndedAt,
			&item.DurationMs, &item.SourceType, &item.SourceApp, &item.Status,
			&tagsJSON, &summary,
		); err != nil {
			return ListSessionsOutput{}, fmt.Errorf("scan session summary: %w", err)
		}
		item.Tags = parseStringSliceJSON(tagsJSON)
		item.SummaryPreview = truncateRunes(strings.TrimSpace(summary), summaryPreviewMaxRunes)
		sessions = append(sessions, item)
	}
	if err := rows.Err(); err != nil {
		return ListSessionsOutput{}, fmt.Errorf("iterate session summaries: %w", err)
	}

	var (
		hasMore    bool
		nextCursor string
	)
	if len(sessions) > limit {
		hasMore = true
		sessions = sessions[:limit]
		last := sessions[len(sessions)-1]
		nextCursor = encodeSessionCursor(last.StartedAt, last.SessionID)
	}

	return ListSessionsOutput{
		Sessions:   sessions,
		NextCursor: nextCursor,
		HasMore:    hasMore,
	}, nil
}

type SpeakerOverview struct {
	SpeakerLabel   string  `json:"speaker_label"`
	DisplayName    string  `json:"display_name,omitempty"`
	TalkDurationMs int64   `json:"talk_duration_ms"`
	TurnCount      int     `json:"turn_count"`
	TalkRatio      float64 `json:"talk_ratio"`
}

type SessionOverview struct {
	SessionID            string                `json:"session_id"`
	Title                string                `json:"title"`
	StartedAt            string                `json:"started_at"`
	EndedAt              string                `json:"ended_at"`
	DurationMs           int64                 `json:"duration_ms"`
	SourceType           string                `json:"source_type"`
	SourceApp            string                `json:"source_app"`
	Status               string                `json:"status"`
	Summary              string                `json:"summary"`
	KeyConclusions       []string              `json:"key_conclusions"`
	ActionItems          []provider.ActionItem `json:"action_items"`
	Tags                 []string              `json:"tags"`
	Speakers             []SpeakerOverview     `json:"speakers"`
	Stats                stats.SessionStats    `json:"stats"`
	TranscriptTotalPages int                   `json:"transcript_total_pages"`
	PendingDraftsCount   int                   `json:"pending_drafts_count"`
}

func (s *Service) GetSessionOverview(ctx context.Context, sessionID string) (SessionOverview, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SessionOverview{}, validationErrorf("session_id is required")
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionOverview{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return SessionOverview{}, fmt.Errorf("get session: %w", err)
	}

	dbSpeakers, err := s.store.ListSessionSpeakers(ctx, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("list session speakers: %w", err)
	}
	speakers := make([]SpeakerOverview, len(dbSpeakers))
	for i, sp := range dbSpeakers {
		speakers[i] = SpeakerOverview{
			SpeakerLabel:   sp.SpeakerLabel,
			DisplayName:    sp.DisplayName,
			TalkDurationMs: sp.TalkDurationMs,
			TurnCount:      sp.TurnCount,
			TalkRatio:      sp.TalkRatio,
		}
	}

	segs, err := s.store.ListTranscriptSegments(ctx, sessionID)
	if err != nil {
		return SessionOverview{}, fmt.Errorf("list session segments: %w", err)
	}
	pages := paginateSegments(segs, DefaultTranscriptPageRunes)

	var pendingCount int
	if err := s.store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM edit_drafts WHERE session_id = ? AND status = 'pending_review'
	`, sessionID).Scan(&pendingCount); err != nil {
		return SessionOverview{}, fmt.Errorf("count pending drafts: %w", err)
	}

	var sessStats stats.SessionStats
	if strings.TrimSpace(sess.StatsJSON) != "" && strings.TrimSpace(sess.StatsJSON) != "{}" {
		_ = json.Unmarshal([]byte(sess.StatsJSON), &sessStats)
	}

	return SessionOverview{
		SessionID:            sess.ID,
		Title:                sess.Title,
		StartedAt:            sess.StartedAt,
		EndedAt:              sess.EndedAt,
		DurationMs:           sess.DurationMs,
		SourceType:           sess.SourceType,
		SourceApp:            sess.SourceApp,
		Status:               sess.Status,
		Summary:              sess.Summary,
		KeyConclusions:       parseStringSliceJSON(sess.KeyConclusionsJSON),
		ActionItems:          parseActionItemsJSON(sess.ActionItemsJSON),
		Tags:                 parseStringSliceJSON(sess.TagsJSON),
		Speakers:             speakers,
		Stats:                sessStats,
		TranscriptTotalPages: len(pages),
		PendingDraftsCount:   pendingCount,
	}, nil
}

type GetTranscriptPageInput struct {
	SessionID string `json:"session_id" jsonschema:"Target session ID"`
	Page      *int   `json:"page,omitempty" jsonschema:"1-based page number (defaults to 1 when from_ms is omitted)"`
	FromMs    *int64 `json:"from_ms,omitempty" jsonschema:"Optional offset in milliseconds to jump to the page containing that timestamp"`
	PageSize  int    `json:"page_size,omitzero" jsonschema:"Target runes per page, clamped to 200..500 (default 350)"`
}

type TranscriptEntry struct {
	Speaker      string `json:"speaker"`
	SpeakerLabel string `json:"speaker_label"`
	StartMs      int64  `json:"start_ms"`
	EndMs        int64  `json:"end_ms"`
	Text         string `json:"text"`
}

type TranscriptPageOutput struct {
	SessionID  string            `json:"session_id"`
	Entries    []TranscriptEntry `json:"entries"`
	Page       int               `json:"page"`
	TotalPages int               `json:"total_pages"`
	HasMore    bool              `json:"has_more"`
	NextPage   *int              `json:"next_page,omitempty"`
	NextFromMs *int64            `json:"next_from_ms,omitempty"`
}

type segmentPage struct {
	startIdx int
	endIdx   int // exclusive
}

func paginateSegments(segs []db.TranscriptSegment, pageSize int) []segmentPage {
	if len(segs) == 0 {
		return nil
	}
	pageSize = clampTranscriptPageSize(pageSize)

	var pages []segmentPage
	i := 0
	for i < len(segs) {
		start := i
		runes := utf8.RuneCountInString(segs[i].Text)
		i++
		for i < len(segs) {
			nextRunes := utf8.RuneCountInString(segs[i].Text)
			if runes+nextRunes > pageSize {
				break
			}
			runes += nextRunes
			i++
		}
		pages = append(pages, segmentPage{startIdx: start, endIdx: i})
	}
	return pages
}

func clampTranscriptPageSize(size int) int {
	if size <= 0 {
		return DefaultTranscriptPageRunes
	}
	if size < MinTranscriptPageRunes {
		return MinTranscriptPageRunes
	}
	if size > MaxTranscriptPageRunes {
		return MaxTranscriptPageRunes
	}
	return size
}

func (s *Service) GetTranscriptPage(ctx context.Context, in GetTranscriptPageInput) (TranscriptPageOutput, error) {
	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		return TranscriptPageOutput{}, validationErrorf("session_id is required")
	}
	if in.Page != nil && in.FromMs != nil {
		return TranscriptPageOutput{}, validationErrorf("specify either page or from_ms, not both")
	}
	if in.Page != nil && *in.Page < 1 {
		return TranscriptPageOutput{}, validationErrorf("page must be >= 1")
	}
	if in.FromMs != nil && *in.FromMs < 0 {
		return TranscriptPageOutput{}, validationErrorf("from_ms must be >= 0")
	}

	if _, err := s.store.GetSession(ctx, sessionID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TranscriptPageOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return TranscriptPageOutput{}, fmt.Errorf("get session: %w", err)
	}

	segs, err := s.store.ListTranscriptSegments(ctx, sessionID)
	if err != nil {
		return TranscriptPageOutput{}, fmt.Errorf("list transcript segments: %w", err)
	}

	dbSpeakers, err := s.store.ListSessionSpeakers(ctx, sessionID)
	if err != nil {
		return TranscriptPageOutput{}, fmt.Errorf("list session speakers: %w", err)
	}
	displayNames := make(map[string]string, len(dbSpeakers))
	for _, sp := range dbSpeakers {
		if sp.DisplayName != "" {
			displayNames[sp.SpeakerLabel] = sp.DisplayName
		}
	}

	pages := paginateSegments(segs, in.PageSize)
	totalPages := len(pages)
	if totalPages == 0 {
		p := 1
		if in.Page != nil {
			p = *in.Page
		}
		return TranscriptPageOutput{
			SessionID:  sessionID,
			Entries:    []TranscriptEntry{},
			Page:       p,
			TotalPages: 0,
			HasMore:    false,
		}, nil
	}

	targetPageIdx := 0
	if in.FromMs != nil {
		targetMs := *in.FromMs
		segIdx := -1
		for idx, seg := range segs {
			if seg.EndMs >= targetMs || seg.StartMs >= targetMs {
				segIdx = idx
				break
			}
		}
		if segIdx < 0 {
			return TranscriptPageOutput{
				SessionID:  sessionID,
				Entries:    []TranscriptEntry{},
				Page:       totalPages,
				TotalPages: totalPages,
				HasMore:    false,
			}, nil
		}
		for pIdx, pg := range pages {
			if segIdx >= pg.startIdx && segIdx < pg.endIdx {
				targetPageIdx = pIdx
				break
			}
		}
	} else if in.Page != nil {
		targetPageIdx = *in.Page - 1
		if targetPageIdx >= totalPages {
			return TranscriptPageOutput{
				SessionID:  sessionID,
				Entries:    []TranscriptEntry{},
				Page:       *in.Page,
				TotalPages: totalPages,
				HasMore:    false,
			}, nil
		}
	}

	pg := pages[targetPageIdx]
	entries := make([]TranscriptEntry, 0, pg.endIdx-pg.startIdx)
	for _, seg := range segs[pg.startIdx:pg.endIdx] {
		entries = append(entries, TranscriptEntry{
			Speaker:      cmp.Or(displayNames[seg.SpeakerLabel], seg.SpeakerLabel),
			SpeakerLabel: seg.SpeakerLabel,
			StartMs:      seg.StartMs,
			EndMs:        seg.EndMs,
			Text:         seg.Text,
		})
	}

	pageNum := targetPageIdx + 1
	out := TranscriptPageOutput{
		SessionID:  sessionID,
		Entries:    entries,
		Page:       pageNum,
		TotalPages: totalPages,
		HasMore:    pageNum < totalPages,
	}
	if out.HasMore {
		nextPage := pageNum + 1
		nextStartMs := segs[pages[targetPageIdx+1].startIdx].StartMs
		out.NextPage = new(nextPage)
		out.NextFromMs = new(nextStartMs)
	}
	return out, nil
}

type GetVoiceStatsInput struct {
	Period string `json:"period" jsonschema:"Aggregation period: day, week, month, or custom"`
	From   string `json:"from,omitempty" jsonschema:"Optional RFC 3339 start timestamp (required for custom period)"`
	To     string `json:"to,omitempty" jsonschema:"Optional RFC 3339 end timestamp (defaults to current UTC time)"`
}

type SourceBreakdown struct {
	SessionCount int     `json:"session_count"`
	DurationMs   int64   `json:"duration_ms"`
	Ratio        float64 `json:"ratio"`
}

type TagCount struct {
	Tag   string `json:"tag"`
	Count int    `json:"count"`
}

type VoiceStatsOutput struct {
	Period             string                     `json:"period"`
	From               string                     `json:"from"`
	To                 string                     `json:"to"`
	TotalDurationMs    int64                      `json:"total_duration_ms"`
	SessionCount       int                        `json:"session_count"`
	BySourceType       map[string]SourceBreakdown `json:"by_source_type"`
	BySourceApp        map[string]SourceBreakdown `json:"by_source_app"`
	SelfTalkDurationMs int64                      `json:"self_talk_duration_ms"`
	SelfTalkRatio      float64                    `json:"self_talk_ratio"`
	RemoteTalkDuration int64                      `json:"remote_talk_duration_ms"`
	TotalTurns         int                        `json:"total_turns"`
	TopTags            []TagCount                 `json:"top_tags"`
	ActionItemsTotal   int                        `json:"action_items_total"`
}

func (s *Service) GetVoiceStats(ctx context.Context, in GetVoiceStatsInput) (VoiceStatsOutput, error) {
	period := strings.ToLower(strings.TrimSpace(in.Period))
	if period == "" {
		return VoiceStatsOutput{}, validationErrorf("period is required (day, week, month, or custom)")
	}

	now := s.now().UTC()
	var (
		fromTime time.Time
		toTime   time.Time
		err      error
	)

	var window time.Duration
	switch period {
	case "day":
		window = 24 * time.Hour
	case "week":
		window = 7 * 24 * time.Hour
	case "month":
		window = 30 * 24 * time.Hour
	case "custom":
	default:
		return VoiceStatsOutput{}, validationErrorf("invalid period %q (expected day, week, month, or custom)", in.Period)
	}

	hasFrom := strings.TrimSpace(in.From) != ""
	hasTo := strings.TrimSpace(in.To) != ""

	if hasTo {
		toTime, err = parseTimestampArg("to", in.To)
		if err != nil {
			return VoiceStatsOutput{}, err
		}
	} else {
		toTime = now
	}

	if hasFrom {
		fromTime, err = parseTimestampArg("from", in.From)
		if err != nil {
			return VoiceStatsOutput{}, err
		}
		if !hasTo && period != "custom" {
			toTime = fromTime.Add(window)
		}
	} else {
		if period == "custom" {
			return VoiceStatsOutput{}, validationErrorf("from is required when period is custom")
		}
		fromTime = toTime.Add(-window)
	}

	if fromTime.After(toTime) {
		return VoiceStatsOutput{}, validationErrorf("from must be <= to")
	}

	fromISO := fromTime.UTC().Format(time.RFC3339)
	toISO := toTime.UTC().Format(time.RFC3339)

	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT id, source_type, source_app, duration_ms, action_items_json, tags_json
		FROM sessions
		WHERE unixepoch(ended_at, 'subsec') >= unixepoch(?, 'subsec')
		  AND unixepoch(started_at, 'subsec') <= unixepoch(?, 'subsec')
	`, db.FormatTimestamp(fromTime), db.FormatTimestamp(toTime))
	if err != nil {
		return VoiceStatsOutput{}, fmt.Errorf("query sessions for voice stats: %w", err)
	}
	defer rows.Close()

	var (
		sessionIDs       []string
		totalDurationMs  int64
		actionItemsTotal int
	)
	bySourceType := make(map[string]SourceBreakdown)
	bySourceApp := make(map[string]SourceBreakdown)
	tagCounts := make(map[string]int)

	for rows.Next() {
		var (
			id, srcType, srcApp string
			durMs               int64
			actionsJSON         string
			tagsJSON            string
		)
		if err := rows.Scan(&id, &srcType, &srcApp, &durMs, &actionsJSON, &tagsJSON); err != nil {
			return VoiceStatsOutput{}, fmt.Errorf("scan voice stats session: %w", err)
		}
		sessionIDs = append(sessionIDs, id)
		totalDurationMs += max(int64(0), durMs)

		st := bySourceType[srcType]
		st.SessionCount++
		st.DurationMs += max(int64(0), durMs)
		bySourceType[srcType] = st

		appKey := cmp.Or(strings.TrimSpace(srcApp), "unknown")
		sa := bySourceApp[appKey]
		sa.SessionCount++
		sa.DurationMs += max(int64(0), durMs)
		bySourceApp[appKey] = sa

		actionItemsTotal += len(parseActionItemsJSON(actionsJSON))
		for _, tag := range parseStringSliceJSON(tagsJSON) {
			if t := strings.TrimSpace(tag); t != "" {
				tagCounts[t]++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return VoiceStatsOutput{}, fmt.Errorf("iterate voice stats sessions: %w", err)
	}

	var (
		selfTalkMs   int64
		remoteTalkMs int64
		totalTurns   int
	)
	if len(sessionIDs) > 0 {
		spRows, err := s.store.Reader().QueryContext(ctx, `
			SELECT sp.speaker_label, sp.talk_duration_ms, sp.turn_count
			FROM session_speakers sp
			JOIN sessions s ON s.id = sp.session_id
			WHERE unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
			  AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
		`, db.FormatTimestamp(fromTime), db.FormatTimestamp(toTime))
		if err != nil {
			return VoiceStatsOutput{}, fmt.Errorf("query speakers for voice stats: %w", err)
		}
		defer spRows.Close()

		for spRows.Next() {
			var (
				label string
				durMs int64
				turns int
			)
			if err := spRows.Scan(&label, &durMs, &turns); err != nil {
				return VoiceStatsOutput{}, fmt.Errorf("scan speaker voice stats: %w", err)
			}
			totalTurns += max(0, turns)
			if label == stats.SelfSpeakerLabel {
				selfTalkMs += max(int64(0), durMs)
			} else {
				remoteTalkMs += max(int64(0), durMs)
			}
		}
		if err := spRows.Err(); err != nil {
			return VoiceStatsOutput{}, fmt.Errorf("iterate speaker voice stats: %w", err)
		}
	}

	for k, v := range bySourceType {
		if totalDurationMs > 0 {
			v.Ratio = float64(v.DurationMs) / float64(totalDurationMs)
		} else if len(sessionIDs) > 0 {
			v.Ratio = float64(v.SessionCount) / float64(len(sessionIDs))
		}
		bySourceType[k] = v
	}
	for k, v := range bySourceApp {
		if totalDurationMs > 0 {
			v.Ratio = float64(v.DurationMs) / float64(totalDurationMs)
		} else if len(sessionIDs) > 0 {
			v.Ratio = float64(v.SessionCount) / float64(len(sessionIDs))
		}
		bySourceApp[k] = v
	}

	var selfRatio float64
	if spoken := selfTalkMs + remoteTalkMs; spoken > 0 {
		selfRatio = float64(selfTalkMs) / float64(spoken)
	}

	topTags := make([]TagCount, 0, len(tagCounts))
	for tag, count := range tagCounts {
		topTags = append(topTags, TagCount{Tag: tag, Count: count})
	}
	slices.SortFunc(topTags, func(a, b TagCount) int {
		if c := cmp.Compare(b.Count, a.Count); c != 0 {
			return c
		}
		return cmp.Compare(a.Tag, b.Tag)
	})
	if len(topTags) > maxTopTags {
		topTags = topTags[:maxTopTags]
	}

	return VoiceStatsOutput{
		Period:             period,
		From:               fromISO,
		To:                 toISO,
		TotalDurationMs:    totalDurationMs,
		SessionCount:       len(sessionIDs),
		BySourceType:       bySourceType,
		BySourceApp:        bySourceApp,
		SelfTalkDurationMs: selfTalkMs,
		SelfTalkRatio:      selfRatio,
		RemoteTalkDuration: remoteTalkMs,
		TotalTurns:         totalTurns,
		TopTags:            topTags,
		ActionItemsTotal:   actionItemsTotal,
	}, nil
}

type IngestAudioInput struct {
	FilePath string         `json:"file_path" jsonschema:"Path to a local regular audio file"`
	Meta     map[string]any `json:"meta" jsonschema:"Metadata object strictly matching ingest-meta.schema.json"`
}

type IngestAudioOutput struct {
	JobID        string `json:"job_id"`
	SessionID    string `json:"session_id"`
	AssetID      string `json:"asset_id"`
	Role         string `json:"role"`
	Deduplicated bool   `json:"deduplicated"`
	Status       string `json:"status"`
}

func (s *Service) IngestAudio(ctx context.Context, in IngestAudioInput) (IngestAudioOutput, error) {
	if in.Meta == nil {
		return IngestAudioOutput{}, validationErrorf("meta is required")
	}
	rawMeta, err := json.Marshal(in.Meta)
	if err != nil {
		return IngestAudioOutput{}, validationErrorf("invalid meta object: %v", err)
	}
	return s.IngestAudioRawMeta(ctx, in.FilePath, rawMeta)
}

func (s *Service) IngestAudioRawMeta(ctx context.Context, filePath string, rawMeta []byte) (IngestAudioOutput, error) {
	if s.ingest == nil {
		return IngestAudioOutput{}, errors.New("ingest service is not configured")
	}
	filePath = strings.TrimSpace(filePath)
	if filePath == "" {
		return IngestAudioOutput{}, validationErrorf("file_path is required")
	}

	meta, err := ingest.ParseAndValidateMeta(rawMeta)
	if err != nil {
		if valErr, ok := errors.AsType[*ingest.ValidationError](err); ok {
			return IngestAudioOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return IngestAudioOutput{}, err
	}

	info, err := os.Stat(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return IngestAudioOutput{}, validationErrorf("audio file does not exist: %s", filePath)
		}
		return IngestAudioOutput{}, fmt.Errorf("stat audio file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return IngestAudioOutput{}, validationErrorf("file_path must point to a regular file")
	}

	f, err := os.Open(filePath)
	if err != nil {
		return IngestAudioOutput{}, fmt.Errorf("open audio file: %w", err)
	}
	defer f.Close()

	res, err := s.ingest.IngestStream(ctx, meta, filepath.Base(filePath), f)
	if err != nil {
		if valErr, ok := errors.AsType[*ingest.ValidationError](err); ok {
			return IngestAudioOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return IngestAudioOutput{}, err
	}

	return IngestAudioOutput{
		JobID:        res.JobID,
		SessionID:    res.SessionID,
		AssetID:      res.AssetID,
		Role:         res.Role,
		Deduplicated: res.Deduplicated,
		Status:       res.Status,
	}, nil
}

type JobStatusOutput struct {
	JobID     string `json:"job_id"`
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Stage     string `json:"stage"`
	Error     string `json:"error,omitempty"`
}

func (s *Service) GetJobStatus(ctx context.Context, jobID string) (JobStatusOutput, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return JobStatusOutput{}, validationErrorf("job_id is required")
	}
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobStatusOutput{}, fmt.Errorf("job %q: %w", jobID, ErrNotFound)
		}
		return JobStatusOutput{}, fmt.Errorf("get job status: %w", err)
	}
	return JobStatusOutput{
		JobID:     job.ID,
		SessionID: job.SessionID,
		Status:    job.Status,
		Stage:     job.Stage,
		Error:     job.LastError,
	}, nil
}

type ProposeEditInput struct {
	SessionID string         `json:"session_id" jsonschema:"Target session ID"`
	EditType  string         `json:"edit_type" jsonschema:"Edit type: rename_speaker, update_summary, update_title, or update_todos"`
	Payload   map[string]any `json:"payload" jsonschema:"Typed edit payload matching edit_type"`
	Reason    string         `json:"reason" jsonschema:"Reason explaining the proposed edit"`
}

type ProposeEditOutput struct {
	DraftID     string `json:"draft_id"`
	DiffPreview string `json:"diff_preview"`
	Status      string `json:"status"`
}

type renameSpeakerPayload struct {
	SpeakerLabel string `json:"speaker_label"`
	DisplayName  string `json:"display_name"`
}

type updateTitlePayload struct {
	Title string `json:"title"`
}

type updateSummaryPayload struct {
	Summary        string   `json:"summary"`
	KeyConclusions []string `json:"key_conclusions,omitempty"`
}

type updateTodosPayload struct {
	ActionItems []provider.ActionItem `json:"action_items"`
}

type EditDraftItem struct {
	DraftID     string `json:"draft_id"`
	SessionID   string `json:"session_id"`
	EditType    string `json:"edit_type"`
	PayloadJSON string `json:"payload_json"`
	DiffPreview string `json:"diff_preview"`
	Reason      string `json:"reason"`
	Status      string `json:"status"`
	Source      string `json:"source"`
	CreatedAt   string `json:"created_at"`
	ReviewedAt  string `json:"reviewed_at,omitempty"`
}

type ListDraftsInput struct {
	SessionID string
	Status    string
}

func (s *Service) ProposeEdit(ctx context.Context, in ProposeEditInput) (ProposeEditOutput, error) {
	if in.Payload == nil {
		return ProposeEditOutput{}, validationErrorf("payload is required")
	}
	rawPayload, err := json.Marshal(in.Payload)
	if err != nil {
		return ProposeEditOutput{}, validationErrorf("invalid payload: %v", err)
	}
	return s.ProposeEditRawPayload(ctx, in.SessionID, in.EditType, rawPayload, in.Reason)
}

func (s *Service) ProposeEditRawPayload(ctx context.Context, sessionID, editType string, rawPayload []byte, reason string) (ProposeEditOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ProposeEditOutput{}, validationErrorf("session_id is required")
	}
	editType = strings.TrimSpace(editType)
	reason = strings.TrimSpace(reason)

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ProposeEditOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return ProposeEditOutput{}, fmt.Errorf("get session for propose_edit: %w", err)
	}

	var (
		canonicalPayload []byte
		diffPreview      string
	)

	switch editType {
	case "rename_speaker":
		var p renameSpeakerPayload
		if err := json.Unmarshal(rawPayload, &p, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid rename_speaker payload: %v", err)
		}
		p.SpeakerLabel = strings.TrimSpace(p.SpeakerLabel)
		p.DisplayName = strings.TrimSpace(p.DisplayName)
		if p.SpeakerLabel == "" {
			return ProposeEditOutput{}, validationErrorf("rename_speaker requires non-empty speaker_label")
		}
		if p.SpeakerLabel == stats.SelfSpeakerLabel {
			return ProposeEditOutput{}, validationErrorf("cannot rename self speaker label %q", stats.SelfSpeakerLabel)
		}
		if p.DisplayName == "" {
			return ProposeEditOutput{}, validationErrorf("rename_speaker requires non-empty display_name")
		}

		exists, currentDisplay, err := s.lookupSessionSpeakerLabel(ctx, sessionID, p.SpeakerLabel)
		if err != nil {
			return ProposeEditOutput{}, err
		}
		if !exists {
			return ProposeEditOutput{}, validationErrorf("speaker_label %q not found in session %q", p.SpeakerLabel, sessionID)
		}
		fromLabel := cmp.Or(currentDisplay, p.SpeakerLabel)
		diffPreview = fmt.Sprintf("%s: %s -> %s", p.SpeakerLabel, fromLabel, p.DisplayName)
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal rename_speaker payload: %w", err)
		}

	case "update_title":
		var p updateTitlePayload
		if err := json.Unmarshal(rawPayload, &p, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_title payload: %v", err)
		}
		p.Title = strings.TrimSpace(p.Title)
		if p.Title == "" {
			return ProposeEditOutput{}, validationErrorf("update_title requires non-empty title")
		}
		oldTitle := cmp.Or(strings.TrimSpace(sess.Title), "(untitled)")
		diffPreview = fmt.Sprintf("%s -> %s", oldTitle, p.Title)
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_title payload: %w", err)
		}

	case "update_summary":
		var p updateSummaryPayload
		if err := json.Unmarshal(rawPayload, &p, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_summary payload: %v", err)
		}
		p.Summary = strings.TrimSpace(p.Summary)
		if p.Summary == "" {
			return ProposeEditOutput{}, validationErrorf("update_summary requires non-empty summary")
		}
		oldSummary := cmp.Or(truncateRunes(strings.TrimSpace(sess.Summary), 80), "(empty)")
		newSummary := truncateRunes(p.Summary, 80)
		if p.KeyConclusions != nil {
			diffPreview = fmt.Sprintf("summary: %s -> %s (key_conclusions: %d)", oldSummary, newSummary, len(p.KeyConclusions))
		} else {
			diffPreview = fmt.Sprintf("summary: %s -> %s", oldSummary, newSummary)
		}
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_summary payload: %w", err)
		}

	case "update_todos":
		var p updateTodosPayload
		if err := json.Unmarshal(rawPayload, &p, json.RejectUnknownMembers(true)); err != nil {
			return ProposeEditOutput{}, validationErrorf("invalid update_todos payload: %v", err)
		}
		if p.ActionItems == nil {
			return ProposeEditOutput{}, validationErrorf("update_todos requires action_items array")
		}
		for i := range p.ActionItems {
			p.ActionItems[i].Task = strings.TrimSpace(p.ActionItems[i].Task)
			p.ActionItems[i].Owner = strings.TrimSpace(p.ActionItems[i].Owner)
			p.ActionItems[i].Deadline = strings.TrimSpace(p.ActionItems[i].Deadline)
			if p.ActionItems[i].Task == "" {
				return ProposeEditOutput{}, validationErrorf("action_items[%d].task must not be empty", i)
			}
		}
		oldItems := parseActionItemsJSON(sess.ActionItemsJSON)
		diffPreview = formatTodosDiffPreview(oldItems, p.ActionItems)
		canonicalPayload, err = json.Marshal(p)
		if err != nil {
			return ProposeEditOutput{}, fmt.Errorf("marshal update_todos payload: %w", err)
		}

	default:
		return ProposeEditOutput{}, validationErrorf("invalid edit_type %q (expected rename_speaker, update_summary, update_title, or update_todos)", editType)
	}

	draftID := uuid.NewV7().String()
	nowStr := db.FormatTimestamp(s.now())

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (
				id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at
			) VALUES (?, ?, ?, ?, ?, ?, 'pending_review', 'external', ?)
		`, draftID, sessionID, editType, string(canonicalPayload), diffPreview, reason, nowStr)
		if err != nil {
			return fmt.Errorf("insert edit draft: %w", err)
		}
		return nil
	}); err != nil {
		return ProposeEditOutput{}, err
	}

	return ProposeEditOutput{
		DraftID:     draftID,
		DiffPreview: diffPreview,
		Status:      "pending_review",
	}, nil
}

func (s *Service) ListDrafts(ctx context.Context, in ListDraftsInput) ([]EditDraftItem, error) {
	status := strings.TrimSpace(in.Status)
	if status != "" && status != "pending_review" && status != "approved" && status != "rejected" {
		return nil, validationErrorf("invalid status %q (expected pending_review, approved, or rejected)", status)
	}

	var (
		sqlBuf strings.Builder
		args   []any
	)
	sqlBuf.WriteString(`
		SELECT id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at, reviewed_at
		FROM edit_drafts
		WHERE 1 = 1
	`)
	if sessID := strings.TrimSpace(in.SessionID); sessID != "" {
		sqlBuf.WriteString(` AND session_id = ?`)
		args = append(args, sessID)
	}
	if status != "" {
		sqlBuf.WriteString(` AND status = ?`)
		args = append(args, status)
	}
	sqlBuf.WriteString(` ORDER BY created_at DESC, id DESC`)

	rows, err := s.store.Reader().QueryContext(ctx, sqlBuf.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list edit drafts: %w", err)
	}
	defer rows.Close()

	out := []EditDraftItem{}
	for rows.Next() {
		var (
			item       EditDraftItem
			reviewedAt sql.NullString
		)
		if err := rows.Scan(
			&item.DraftID, &item.SessionID, &item.EditType, &item.PayloadJSON, &item.DiffPreview,
			&item.Reason, &item.Status, &item.Source, &item.CreatedAt, &reviewedAt,
		); err != nil {
			return nil, fmt.Errorf("scan edit draft: %w", err)
		}
		if reviewedAt.Valid {
			item.ReviewedAt = reviewedAt.String
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate edit drafts: %w", err)
	}
	return out, nil
}

func (s *Service) ApproveDraft(ctx context.Context, draftID string) (EditDraftItem, error) {
	draftID = strings.TrimSpace(draftID)
	if draftID == "" {
		return EditDraftItem{}, validationErrorf("draft_id is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	var approved EditDraftItem

	err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		d, err := loadDraftTx(ctx, tx, draftID)
		if err != nil {
			return err
		}
		if d.Status != "pending_review" {
			return fmt.Errorf("draft %q is already %s: %w", draftID, d.Status, ErrConflict)
		}

		// Apply strictly scoped metadata mutations; transcript_segments is NEVER written here.
		switch d.EditType {
		case "rename_speaker":
			var p renameSpeakerPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode rename_speaker payload: %w", err)
			}
			p.SpeakerLabel = strings.TrimSpace(p.SpeakerLabel)
			p.DisplayName = strings.TrimSpace(p.DisplayName)
			if p.SpeakerLabel == "" || p.SpeakerLabel == stats.SelfSpeakerLabel || p.DisplayName == "" {
				return validationErrorf("invalid rename_speaker draft payload")
			}

			speakerID, err := upsertSpeakerTx(ctx, tx, p.DisplayName, nowStr)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (
					session_id, speaker_label, speaker_id, display_name,
					talk_duration_ms, turn_count, talk_ratio, updated_at
				) VALUES (?, ?, ?, ?, 0, 0, 0, ?)
				ON CONFLICT(session_id, speaker_label) DO UPDATE SET
					speaker_id = excluded.speaker_id,
					display_name = excluded.display_name,
					updated_at = excluded.updated_at
			`, d.SessionID, p.SpeakerLabel, speakerID, p.DisplayName, nowStr); err != nil {
				return fmt.Errorf("apply rename_speaker draft: %w", err)
			}

		case "update_title":
			var p updateTitlePayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_title payload: %w", err)
			}
			if strings.TrimSpace(p.Title) == "" {
				return validationErrorf("invalid update_title draft payload")
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET title = ?, updated_at = ? WHERE id = ?
			`, strings.TrimSpace(p.Title), nowStr, d.SessionID); err != nil {
				return fmt.Errorf("apply update_title draft: %w", err)
			}

		case "update_summary":
			var p updateSummaryPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_summary payload: %w", err)
			}
			if strings.TrimSpace(p.Summary) == "" {
				return validationErrorf("invalid update_summary draft payload")
			}
			if p.KeyConclusions != nil {
				kcBytes, err := json.Marshal(p.KeyConclusions)
				if err != nil {
					return fmt.Errorf("marshal key_conclusions: %w", err)
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions SET summary = ?, key_conclusions_json = ?, updated_at = ? WHERE id = ?
				`, strings.TrimSpace(p.Summary), string(kcBytes), nowStr, d.SessionID); err != nil {
					return fmt.Errorf("apply update_summary draft with conclusions: %w", err)
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions SET summary = ?, updated_at = ? WHERE id = ?
				`, strings.TrimSpace(p.Summary), nowStr, d.SessionID); err != nil {
					return fmt.Errorf("apply update_summary draft: %w", err)
				}
			}

		case "update_todos":
			var p updateTodosPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				return fmt.Errorf("decode update_todos payload: %w", err)
			}
			if p.ActionItems == nil {
				return validationErrorf("invalid update_todos draft payload")
			}
			itemsBytes, err := json.Marshal(p.ActionItems)
			if err != nil {
				return fmt.Errorf("marshal action_items: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET action_items_json = ?, updated_at = ? WHERE id = ?
			`, string(itemsBytes), nowStr, d.SessionID); err != nil {
				return fmt.Errorf("apply update_todos draft: %w", err)
			}

		default:
			return validationErrorf("unsupported edit_type %q", d.EditType)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE edit_drafts SET status = 'approved', reviewed_at = ? WHERE id = ?
		`, nowStr, draftID); err != nil {
			return fmt.Errorf("mark draft approved: %w", err)
		}

		d.Status = "approved"
		d.ReviewedAt = nowStr
		approved = d
		return nil
	})
	if err != nil {
		return EditDraftItem{}, err
	}
	return approved, nil
}

func (s *Service) RejectDraft(ctx context.Context, draftID string) (EditDraftItem, error) {
	draftID = strings.TrimSpace(draftID)
	if draftID == "" {
		return EditDraftItem{}, validationErrorf("draft_id is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	var rejected EditDraftItem

	err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		d, err := loadDraftTx(ctx, tx, draftID)
		if err != nil {
			return err
		}
		if d.Status != "pending_review" {
			return fmt.Errorf("draft %q is already %s: %w", draftID, d.Status, ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE edit_drafts SET status = 'rejected', reviewed_at = ? WHERE id = ?
		`, nowStr, draftID); err != nil {
			return fmt.Errorf("mark draft rejected: %w", err)
		}
		d.Status = "rejected"
		d.ReviewedAt = nowStr
		rejected = d
		return nil
	})
	if err != nil {
		return EditDraftItem{}, err
	}
	return rejected, nil
}

func loadDraftTx(ctx context.Context, tx *sql.Tx, draftID string) (EditDraftItem, error) {
	var (
		d          EditDraftItem
		reviewedAt sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at, reviewed_at
		FROM edit_drafts
		WHERE id = ?
	`, draftID).Scan(
		&d.DraftID, &d.SessionID, &d.EditType, &d.PayloadJSON, &d.DiffPreview,
		&d.Reason, &d.Status, &d.Source, &d.CreatedAt, &reviewedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return EditDraftItem{}, fmt.Errorf("draft %q: %w", draftID, ErrNotFound)
	}
	if err != nil {
		return EditDraftItem{}, fmt.Errorf("load draft %q: %w", draftID, err)
	}
	if reviewedAt.Valid {
		d.ReviewedAt = reviewedAt.String
	}
	return d, nil
}

func upsertSpeakerTx(ctx context.Context, tx *sql.Tx, displayName, nowStr string) (string, error) {
	var existingID string
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM speakers WHERE display_name = ? AND is_self = 0 ORDER BY created_at ASC LIMIT 1
	`, displayName).Scan(&existingID)
	if err == nil {
		if _, updErr := tx.ExecContext(ctx, `UPDATE speakers SET updated_at = ? WHERE id = ?`, nowStr, existingID); updErr != nil {
			return "", fmt.Errorf("touch speaker %s: %w", existingID, updErr)
		}
		return existingID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("lookup speaker %q: %w", displayName, err)
	}

	speakerID := uuid.NewV7().String()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES (?, ?, 0, '', ?, ?)
	`, speakerID, displayName, nowStr, nowStr); err != nil {
		return "", fmt.Errorf("insert speaker %q: %w", displayName, err)
	}
	return speakerID, nil
}

func (s *Service) lookupSessionSpeakerLabel(ctx context.Context, sessionID, speakerLabel string) (bool, string, error) {
	var displayName string
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT display_name FROM session_speakers WHERE session_id = ? AND speaker_label = ?
	`, sessionID, speakerLabel).Scan(&displayName)
	if err == nil {
		return true, displayName, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, "", fmt.Errorf("lookup session speaker: %w", err)
	}

	var exists bool
	if err := s.store.Reader().QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM transcript_segments WHERE session_id = ? AND speaker_label = ?)
	`, sessionID, speakerLabel).Scan(&exists); err != nil {
		return false, "", fmt.Errorf("lookup transcript speaker: %w", err)
	}
	return exists, "", nil
}

func parseTimestampArg(name, raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, validationErrorf("invalid %s timestamp (expected RFC 3339): %v", name, err)
	}
	return t.UTC(), nil
}

func parseStringSliceJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

func parseActionItemsJSON(raw string) []provider.ActionItem {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" {
		return []provider.ActionItem{}
	}
	var out []provider.ActionItem
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || out == nil {
		return []provider.ActionItem{}
	}
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func formatTodosDiffPreview(oldItems, newItems []provider.ActionItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "action_items: %d -> %d", len(oldItems), len(newItems))
	for i, item := range newItems {
		if i >= 3 {
			fmt.Fprintf(&b, "; +%d more", len(newItems)-i)
			break
		}
		if i == 0 {
			b.WriteString(" [")
		} else {
			b.WriteString("; ")
		}
		b.WriteString(item.Task)
		if item.Owner != "" {
			b.WriteString(" (@")
			b.WriteString(item.Owner)
			b.WriteByte(')')
		}
		if i == len(newItems)-1 || i == 2 {
			b.WriteByte(']')
		}
	}
	return b.String()
}
