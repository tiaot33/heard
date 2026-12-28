package service

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	maxDigestTopSpeakers = 15

	ErrCodeLLMUnconfigured = "llm_unconfigured"
	ErrCodeBudgetExceeded  = "budget_exceeded"
)

type DigestSpeakerStat struct {
	SpeakerLabel   string   `json:"speaker_label"`
	SpeakerID      string   `json:"speaker_id,omitempty"`
	DisplayName    string   `json:"display_name"`
	IsSelf         bool     `json:"is_self,omitzero"`
	SessionCount   int      `json:"session_count"`
	TalkDurationMs int64    `json:"talk_duration_ms"`
	SessionIDs     []string `json:"session_ids"`
}

type DigestSessionRef struct {
	SessionID  string `json:"session_id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	StartedAt  string `json:"started_at"`
	DurationMs int64  `json:"duration_ms"`
}

type DigestContent struct {
	Overview        string                `json:"overview"`
	MainConclusions []provider.DigestItem `json:"main_conclusions"`
	FollowUps       []provider.DigestItem `json:"follow_ups"`
	VoiceNotes      []provider.DigestItem `json:"voice_notes"`
	TopSpeakers     []DigestSpeakerStat   `json:"top_speakers"`
	Sessions        []DigestSessionRef    `json:"sessions"`
}

type DigestResponse struct {
	PeriodType           string         `json:"period_type"`
	PeriodKey            string         `json:"period_key"`
	Date                 string         `json:"date"`
	From                 string         `json:"from"`
	To                   string         `json:"to"`
	Timezone             string         `json:"timezone"`
	Cached               bool           `json:"cached"`
	FromCache            bool           `json:"from_cache,omitzero"`
	Stale                bool           `json:"stale"`
	EligibleSessionCount int            `json:"eligible_session_count"`
	SessionCount         int            `json:"session_count"`
	GeneratedAt          string         `json:"generated_at,omitempty"`
	SourceMaxUpdatedAt   string         `json:"source_max_updated_at,omitempty"`
	EmptyReason          string         `json:"empty_reason,omitempty"`
	Digest               *DigestContent `json:"digest,omitempty"`
}

type GenerateDigestInput struct {
	Period string `json:"period"`
	Date   string `json:"date"`
	Force  bool   `json:"force,omitzero"`
}

type resolvedDigestWindow struct {
	PeriodType string
	PeriodKey  string
	Date       string
	FromLocal  time.Time
	ToLocal    time.Time
	Timezone   string
}

func resolveDigestWindow(periodRaw, dateRaw string, loc *time.Location, now time.Time) (resolvedDigestWindow, error) {
	if loc == nil {
		loc = time.UTC
	}
	period := strings.ToLower(strings.TrimSpace(periodRaw))
	if period == "" {
		period = db.DigestPeriodDaily
	}
	if !db.IsValidDigestPeriod(period) {
		return resolvedDigestWindow{}, validationErrorf("invalid period %q (expected daily or weekly)", periodRaw)
	}

	dateTrim := strings.TrimSpace(dateRaw)
	var baseDate time.Time
	if dateTrim == "" {
		localNow := now.In(loc)
		baseDate = time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, time.UTC)
	} else if period == db.DigestPeriodWeekly && isISOWeekKey(dateTrim) {
		monday, err := parseISOWeekMonday(dateTrim)
		if err != nil {
			return resolvedDigestWindow{}, err
		}
		baseDate = monday
	} else {
		if len(dateTrim) != 10 {
			return resolvedDigestWindow{}, validationErrorf("invalid date %q (expected YYYY-MM-DD)", dateRaw)
		}
		d, err := time.ParseInLocation("2006-01-02", dateTrim, time.UTC)
		if err != nil {
			return resolvedDigestWindow{}, validationErrorf("invalid date %q (expected YYYY-MM-DD)", dateRaw)
		}
		baseDate = d
	}

	tzName := loc.String()
	if period == db.DigestPeriodDaily {
		fromLocal := startOfLocalDay(baseDate.Year(), baseDate.Month(), baseDate.Day(), loc)
		nextDay := baseDate.AddDate(0, 0, 1)
		toLocal := startOfLocalDay(nextDay.Year(), nextDay.Month(), nextDay.Day(), loc)
		key := baseDate.Format("2006-01-02")
		return resolvedDigestWindow{
			PeriodType: db.DigestPeriodDaily,
			PeriodKey:  key,
			Date:       key,
			FromLocal:  fromLocal,
			ToLocal:    toLocal,
			Timezone:   tzName,
		}, nil
	}

	// ISO week: Monday 00:00:00 through next Monday 00:00:00 in server timezone.
	offsetToMonday := (int(baseDate.Weekday()) + 6) % 7
	monday := baseDate.AddDate(0, 0, -offsetToMonday)
	nextMonday := monday.AddDate(0, 0, 7)
	isoYear, isoWeek := monday.ISOWeek()
	fromLocal := startOfLocalDay(monday.Year(), monday.Month(), monday.Day(), loc)
	toLocal := startOfLocalDay(nextMonday.Year(), nextMonday.Month(), nextMonday.Day(), loc)
	return resolvedDigestWindow{
		PeriodType: db.DigestPeriodWeekly,
		PeriodKey:  fmt.Sprintf("%04d-W%02d", isoYear, isoWeek),
		Date:       monday.Format("2006-01-02"),
		FromLocal:  fromLocal,
		ToLocal:    toLocal,
		Timezone:   tzName,
	}, nil
}

func isISOWeekKey(raw string) bool {
	if len(raw) != 8 {
		return false
	}
	return (raw[4] == '-' && (raw[5] == 'W' || raw[5] == 'w'))
}

func parseISOWeekMonday(raw string) (time.Time, error) {
	year, err1 := strconv.Atoi(raw[:4])
	week, err2 := strconv.Atoi(raw[6:8])
	if err1 != nil || err2 != nil || year < 1970 || year > 9999 || week < 1 || week > 53 {
		return time.Time{}, validationErrorf("invalid ISO week %q (expected YYYY-Www)", raw)
	}
	// ISO week 1 is the week containing Jan 4.
	jan4 := time.Date(year, time.January, 4, 0, 0, 0, 0, time.UTC)
	offset := (int(jan4.Weekday()) + 6) % 7
	week1Monday := jan4.AddDate(0, 0, -offset)
	monday := week1Monday.AddDate(0, 0, (week-1)*7)
	y, w := monday.ISOWeek()
	if y != year || w != week {
		return time.Time{}, validationErrorf("invalid ISO week %q", raw)
	}
	return monday, nil
}

func isDigestStale(rec db.DigestRecord, currentCount int, currentMaxUpdatedAt string) bool {
	if rec.SessionCount != currentCount {
		return true
	}
	return normalizeTimestampForCompare(rec.SourceMaxUpdatedAt) != normalizeTimestampForCompare(currentMaxUpdatedAt)
}

func normalizeTimestampForCompare(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if ts, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return db.FormatTimestamp(ts.UTC())
	}
	return trimmed
}

func (s *Service) GetDigest(ctx context.Context, period, date string) (DigestResponse, error) {
	win, err := resolveDigestWindow(period, date, s.defaultLocation(), s.now())
	if err != nil {
		return DigestResponse{}, err
	}

	eligible, maxUpdatedAt, err := s.store.ListDigestEligibleSessions(ctx, win.FromLocal.UTC(), win.ToLocal.UTC())
	if err != nil {
		return DigestResponse{}, fmt.Errorf("list digest eligible sessions: %w", err)
	}

	resp := DigestResponse{
		PeriodType:           win.PeriodType,
		PeriodKey:            win.PeriodKey,
		Date:                 win.Date,
		From:                 win.FromLocal.Format(time.RFC3339),
		To:                   win.ToLocal.Format(time.RFC3339),
		Timezone:             win.Timezone,
		EligibleSessionCount: len(eligible),
	}

	rec, found, err := s.store.GetDigest(ctx, win.PeriodType, win.PeriodKey)
	if err != nil {
		return DigestResponse{}, fmt.Errorf("get cached digest: %w", err)
	}
	if !found {
		if len(eligible) == 0 {
			resp.EmptyReason = "该时间范围内暂无已完成的本人参与会议、对话或语音备忘，无需生成简报。"
		}
		return resp, nil
	}

	var content DigestContent
	if err := json.Unmarshal([]byte(rec.ContentJSON), &content); err != nil {
		return DigestResponse{}, fmt.Errorf("decode cached digest content: %w", err)
	}
	normalizeDigestContent(&content, eligible)

	resp.Cached = true
	resp.FromCache = true
	resp.Stale = isDigestStale(rec, len(eligible), maxUpdatedAt)
	resp.SessionCount = rec.SessionCount
	resp.GeneratedAt = rec.GeneratedAt
	resp.SourceMaxUpdatedAt = rec.SourceMaxUpdatedAt
	resp.Digest = &content
	return resp, nil
}

func (s *Service) GenerateDigest(ctx context.Context, in GenerateDigestInput) (DigestResponse, error) {
	win, err := resolveDigestWindow(in.Period, in.Date, s.defaultLocation(), s.now())
	if err != nil {
		return DigestResponse{}, err
	}

	eligible, maxUpdatedAt, err := s.store.ListDigestEligibleSessions(ctx, win.FromLocal.UTC(), win.ToLocal.UTC())
	if err != nil {
		return DigestResponse{}, fmt.Errorf("list digest eligible sessions: %w", err)
	}

	baseResp := DigestResponse{
		PeriodType:           win.PeriodType,
		PeriodKey:            win.PeriodKey,
		Date:                 win.Date,
		From:                 win.FromLocal.Format(time.RFC3339),
		To:                   win.ToLocal.Format(time.RFC3339),
		Timezone:             win.Timezone,
		EligibleSessionCount: len(eligible),
	}

	if len(eligible) == 0 {
		// Clear stale cache if all prior sessions in this period were removed/folded.
		_ = s.store.DeleteDigest(ctx, win.PeriodType, win.PeriodKey)
		baseResp.EmptyReason = "该时间范围内暂无符合条件的已完成会话（已自动跳过杂音、重复副本与非本人参与录音），未消耗 LLM Token。"
		return baseResp, nil
	}

	if !in.Force {
		rec, found, err := s.store.GetDigest(ctx, win.PeriodType, win.PeriodKey)
		if err != nil {
			return DigestResponse{}, fmt.Errorf("check digest cache: %w", err)
		}
		if found && !isDigestStale(rec, len(eligible), maxUpdatedAt) {
			var content DigestContent
			if err := json.Unmarshal([]byte(rec.ContentJSON), &content); err == nil {
				normalizeDigestContent(&content, eligible)
				baseResp.Cached = true
				baseResp.FromCache = true
				baseResp.Stale = false
				baseResp.SessionCount = rec.SessionCount
				baseResp.GeneratedAt = rec.GeneratedAt
				baseResp.SourceMaxUpdatedAt = rec.SourceMaxUpdatedAt
				baseResp.Digest = &content
				return baseResp, nil
			}
		}
	}

	digestLLM := s.currentDigestLLM()
	if digestLLM == nil {
		return DigestResponse{}, &CodedError{
			Code:    ErrCodeLLMUnconfigured,
			Message: "未配置大语言模型（LLM），请先在「方案配置」中完成 LLM 配置后再生成简报。",
			Status:  http.StatusServiceUnavailable,
		}
	}

	provName, modelName := resolveProviderIdentity(digestLLM)
	if provName == "" {
		provName = "openai_compat"
	}

	if dec := s.CheckPaidCloudBudget(ctx, db.UsageStageDigest, provName); dec.Blocked {
		return DigestResponse{}, &CodedError{
			Code:    ErrCodeBudgetExceeded,
			Message: cmp.Or(dec.Message, "今日付费云端额度已达上限，已熔断暂停简报生成。"),
			Status:  http.StatusTooManyRequests,
		}
	}

	llmReq := buildProviderDigestRequest(win, eligible)
	start := time.Now()
	llmRes, err := digestLLM.GenerateDigest(ctx, llmReq)
	latencyMs := llmRes.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = time.Since(start).Milliseconds()
	}

	status, errCode := provider.ClassifyUsageError(err)
	s.RecordUsageEvent(ctx, db.UsageEvent{
		Stage:            db.UsageStageDigest,
		Provider:         cmp.Or(llmRes.Usage.Provider, provName),
		Model:            cmp.Or(llmRes.Usage.Model, modelName),
		InputTokens:      llmRes.Usage.InputTokens,
		AudioInputTokens: llmRes.Usage.AudioInputTokens,
		OutputTokens:     llmRes.Usage.OutputTokens,
		ReasoningTokens:  llmRes.Usage.ReasoningTokens,
		CachedTokens:     llmRes.Usage.CachedTokens,
		LatencyMs:        latencyMs,
		Status:           status,
		ErrorCode:        errCode,
	})
	if err != nil {
		return DigestResponse{}, fmt.Errorf("generate digest via LLM: %w", err)
	}

	validIDs := make(map[string]bool, len(eligible))
	for _, sess := range eligible {
		validIDs[sess.ID] = true
	}

	content := DigestContent{
		Overview:        strings.TrimSpace(llmRes.Overview),
		MainConclusions: filterValidDigestItems(llmRes.MainConclusions, validIDs),
		FollowUps:       filterValidDigestItems(llmRes.FollowUps, validIDs),
		VoiceNotes:      filterValidDigestItems(llmRes.VoiceNotes, validIDs),
		TopSpeakers:     aggregateDigestTopSpeakers(eligible),
		Sessions:        buildDigestSessionRefs(eligible),
	}

	encoded, err := json.Marshal(content)
	if err != nil {
		return DigestResponse{}, fmt.Errorf("encode digest content: %w", err)
	}

	rec, err := s.store.UpsertDigest(ctx, db.DigestRecord{
		PeriodType:         win.PeriodType,
		PeriodKey:          win.PeriodKey,
		ContentJSON:        string(encoded),
		SessionCount:       len(eligible),
		GeneratedAt:        db.FormatTimestamp(s.now()),
		SourceMaxUpdatedAt: maxUpdatedAt,
	})
	if err != nil {
		return DigestResponse{}, fmt.Errorf("save generated digest: %w", err)
	}

	baseResp.Cached = true
	baseResp.FromCache = false
	baseResp.Stale = false
	baseResp.SessionCount = rec.SessionCount
	baseResp.GeneratedAt = rec.GeneratedAt
	baseResp.SourceMaxUpdatedAt = rec.SourceMaxUpdatedAt
	baseResp.Digest = &content
	return baseResp, nil
}

func resolveProviderIdentity(p any) (provName, modelName string) {
	if id, ok := p.(provider.ProviderIdentity); ok {
		return strings.TrimSpace(id.ProviderName()), strings.TrimSpace(id.ModelName())
	}
	return "", ""
}

func buildProviderDigestRequest(win resolvedDigestWindow, sessions []db.DigestSourceSession) provider.DigestRequest {
	items := make([]provider.DigestSessionInput, len(sessions))
	for i, sess := range sessions {
		speakers := make([]string, 0, len(sess.Speakers))
		for _, sp := range sess.Speakers {
			name := cmp.Or(strings.TrimSpace(sp.DisplayName), strings.TrimSpace(sp.SpeakerLabel))
			if name != "" && !slices.Contains(speakers, name) {
				speakers = append(speakers, name)
			}
		}
		items[i] = provider.DigestSessionInput{
			SessionID:      sess.ID,
			Title:          strings.TrimSpace(sess.Title),
			Kind:           sess.Kind,
			StartedAt:      sess.StartedAt,
			DurationMs:     sess.DurationMs,
			SourceType:     sess.SourceType,
			SourceApp:      sess.SourceApp,
			Summary:        strings.TrimSpace(sess.Summary),
			KeyConclusions: parseStringSliceJSON(sess.KeyConclusionsJSON),
			Speakers:       speakers,
			Tags:           parseNormalizedTagsJSON(sess.TagsJSON),
		}
	}
	return provider.DigestRequest{
		PeriodType: win.PeriodType,
		PeriodKey:  win.PeriodKey,
		From:       win.FromLocal.Format(time.RFC3339),
		To:         win.ToLocal.Format(time.RFC3339),
		Timezone:   win.Timezone,
		Sessions:   items,
	}
}

func filterValidDigestItems(items []provider.DigestItem, validIDs map[string]bool) []provider.DigestItem {
	out := make([]provider.DigestItem, 0, len(items))
	for _, it := range items {
		text := strings.TrimSpace(it.Text)
		if text == "" {
			continue
		}
		ids := make([]string, 0, len(it.SessionIDs))
		for _, id := range it.SessionIDs {
			trimmed := strings.TrimSpace(id)
			if trimmed != "" && validIDs[trimmed] && !slices.Contains(ids, trimmed) {
				ids = append(ids, trimmed)
			}
		}
		out = append(out, provider.DigestItem{
			Text:       text,
			SessionIDs: ids,
		})
	}
	return out
}

func aggregateDigestTopSpeakers(sessions []db.DigestSourceSession) []DigestSpeakerStat {
	type speakerAgg struct {
		stat     DigestSpeakerStat
		seenSess map[string]bool
	}
	byKey := make(map[string]*speakerAgg)
	for _, sess := range sessions {
		for _, sp := range sess.Speakers {
			label := strings.TrimSpace(sp.SpeakerLabel)
			name := cmp.Or(strings.TrimSpace(sp.DisplayName), label)
			if name == "" {
				continue
			}
			var key string
			switch {
			case sp.IsSelf:
				key = "self"
			case strings.TrimSpace(sp.SpeakerID) != "":
				key = "id:" + strings.TrimSpace(sp.SpeakerID)
			case strings.TrimSpace(sp.DisplayName) != "":
				key = "name:" + strings.ToLower(strings.TrimSpace(sp.DisplayName))
			default:
				key = "label:" + sess.ID + ":" + label
			}
			agg, ok := byKey[key]
			if !ok {
				displayName := name
				if sp.IsSelf {
					displayName = cmp.Or(strings.TrimSpace(sp.DisplayName), "我")
				}
				agg = &speakerAgg{
					stat: DigestSpeakerStat{
						SpeakerLabel: label,
						SpeakerID:    strings.TrimSpace(sp.SpeakerID),
						DisplayName:  displayName,
						IsSelf:       sp.IsSelf,
					},
					seenSess: make(map[string]bool),
				}
				byKey[key] = agg
			}
			agg.stat.TalkDurationMs += max(int64(0), sp.TalkDurationMs)
			if !agg.seenSess[sess.ID] {
				agg.seenSess[sess.ID] = true
				agg.stat.SessionCount++
				agg.stat.SessionIDs = append(agg.stat.SessionIDs, sess.ID)
			}
		}
	}

	out := make([]DigestSpeakerStat, 0, len(byKey))
	for _, agg := range byKey {
		if agg.stat.SessionIDs == nil {
			agg.stat.SessionIDs = []string{}
		}
		out = append(out, agg.stat)
	}
	slices.SortFunc(out, func(a, b DigestSpeakerStat) int {
		if a.IsSelf != b.IsSelf {
			// Put non-self frequent collaborators right alongside self, ranked by session_count then talk_duration_ms.
			if c := cmp.Compare(b.SessionCount, a.SessionCount); c != 0 {
				return c
			}
			if c := cmp.Compare(b.TalkDurationMs, a.TalkDurationMs); c != 0 {
				return c
			}
			if a.IsSelf {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.SessionCount, a.SessionCount); c != 0 {
			return c
		}
		if c := cmp.Compare(b.TalkDurationMs, a.TalkDurationMs); c != 0 {
			return c
		}
		return cmp.Compare(a.DisplayName, b.DisplayName)
	})
	if len(out) > maxDigestTopSpeakers {
		out = out[:maxDigestTopSpeakers]
	}
	return out
}

func buildDigestSessionRefs(sessions []db.DigestSourceSession) []DigestSessionRef {
	refs := make([]DigestSessionRef, len(sessions))
	for i, sess := range sessions {
		refs[i] = DigestSessionRef{
			SessionID:  sess.ID,
			Title:      cmp.Or(strings.TrimSpace(sess.Title), "(无标题)"),
			Kind:       sess.Kind,
			StartedAt:  sess.StartedAt,
			DurationMs: sess.DurationMs,
		}
	}
	return refs
}

func normalizeDigestContent(content *DigestContent, eligible []db.DigestSourceSession) {
	if content.MainConclusions == nil {
		content.MainConclusions = []provider.DigestItem{}
	}
	for i := range content.MainConclusions {
		if content.MainConclusions[i].SessionIDs == nil {
			content.MainConclusions[i].SessionIDs = []string{}
		}
	}
	if content.FollowUps == nil {
		content.FollowUps = []provider.DigestItem{}
	}
	for i := range content.FollowUps {
		if content.FollowUps[i].SessionIDs == nil {
			content.FollowUps[i].SessionIDs = []string{}
		}
	}
	if content.VoiceNotes == nil {
		content.VoiceNotes = []provider.DigestItem{}
	}
	for i := range content.VoiceNotes {
		if content.VoiceNotes[i].SessionIDs == nil {
			content.VoiceNotes[i].SessionIDs = []string{}
		}
	}
	if content.TopSpeakers == nil {
		content.TopSpeakers = []DigestSpeakerStat{}
	}
	for i := range content.TopSpeakers {
		if content.TopSpeakers[i].SessionIDs == nil {
			content.TopSpeakers[i].SessionIDs = []string{}
		}
	}
	if len(eligible) > 0 {
		// Merge current session refs so titles/metadata stay fresh on cache read.
		seen := make(map[string]bool, len(eligible))
		merged := buildDigestSessionRefs(eligible)
		for _, r := range merged {
			seen[r.SessionID] = true
		}
		for _, prev := range content.Sessions {
			if prev.SessionID != "" && !seen[prev.SessionID] {
				merged = append(merged, prev)
				seen[prev.SessionID] = true
			}
		}
		content.Sessions = merged
	} else if content.Sessions == nil {
		content.Sessions = []DigestSessionRef{}
	}
}
