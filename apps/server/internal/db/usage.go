package db

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"uuid"
)

const (
	UsageStageASR         = "asr"
	UsageStageAudioRefine = "audio_refine"
	UsageStageTextCorrect = "text_correct"
	UsageStageSummarize   = "summarize"
	UsageStageEmbedding   = "embedding"
	UsageStageRelisten    = "relisten"
	UsageStageDigest      = "digest"

	UsageStatusOK          = "ok"
	UsageStatusError       = "error"
	UsageStatusRateLimited = "rate_limited"
	UsageStatusTimeout     = "timeout"

	DefaultUsageRetentionDays = 180

	RuntimeSettingsKeyUsagePricing     = "usage_pricing"
	RuntimeSettingsKeyUsageBudget      = "usage_budget"
	RuntimeSettingsKeyModelsDevPricing = "models_dev_pricing_cache"
)

func IsValidUsageStage(stage string) bool {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case UsageStageASR,
		UsageStageAudioRefine,
		UsageStageTextCorrect,
		UsageStageSummarize,
		UsageStageEmbedding,
		UsageStageRelisten,
		UsageStageDigest:
		return true
	default:
		return false
	}
}

func NormalizeUsageStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case UsageStatusOK:
		return UsageStatusOK
	case UsageStatusRateLimited:
		return UsageStatusRateLimited
	case UsageStatusTimeout:
		return UsageStatusTimeout
	default:
		return UsageStatusError
	}
}

// UsageEvent records a single external or local model invocation in the SQLite
// usage ledger. EstimatedCostUSD is frozen at write time using the active
// pricing snapshot so later price edits never retroactively mutate historical spend.
type UsageEvent struct {
	ID               string  `json:"id"`
	CreatedAt        string  `json:"created_at"`
	SessionID        string  `json:"session_id,omitempty"`
	JobID            string  `json:"job_id,omitempty"`
	Stage            string  `json:"stage"`
	Provider         string  `json:"provider"`
	Model            string  `json:"model"`
	AudioDurationMs  int64   `json:"audio_duration_ms"`
	InputTokens      int64   `json:"input_tokens"`
	AudioInputTokens int64   `json:"audio_input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	LatencyMs        int64   `json:"latency_ms"`
	Status           string  `json:"status"`
	ErrorCode        string  `json:"error_code,omitempty"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
}

// ModelPricingRule defines unit pricing for a model or provider in USD.
type ModelPricingRule struct {
	Provider            string  `json:"provider,omitempty"`
	Model               string  `json:"model"`
	DisplayName         string  `json:"display_name,omitempty"`
	InputPer1MUSD       float64 `json:"input_per_1m_usd"`
	CachedInputPer1MUSD float64 `json:"cached_input_per_1m_usd"`
	AudioInputPer1MUSD  float64 `json:"audio_input_per_1m_usd"`
	OutputPer1MUSD      float64 `json:"output_per_1m_usd"`
	ReasoningPer1MUSD   float64 `json:"reasoning_per_1m_usd,omitzero"`
	AudioPerHourUSD     float64 `json:"audio_per_hour_usd"`
	Free                bool    `json:"free,omitzero"`
}

// ModelsDevPriceEntry is a compact cached pricing snapshot synced from models.dev/api.json.
type ModelsDevPriceEntry struct {
	Provider   string  `json:"p,omitempty"`
	Input      float64 `json:"i,omitzero"`
	CacheRead  float64 `json:"cr,omitzero"`
	InputAudio float64 `json:"ia,omitzero"`
	Output     float64 `json:"o,omitzero"`
	Reasoning  float64 `json:"r,omitzero"`
}

// ModelsDevPricingCache stores the compacted models.dev catalog in SQLite runtime_settings.
type ModelsDevPricingCache struct {
	SourceURL     string                         `json:"source_url"`
	ETag          string                         `json:"etag,omitempty"`
	SyncedAt      string                         `json:"synced_at,omitempty"`
	LastCheckedAt string                         `json:"last_checked_at,omitempty"`
	ModelCount    int                            `json:"model_count"`
	Models        map[string]ModelsDevPriceEntry `json:"models"`
}

type UsagePricingSettings struct {
	USDToCNY        float64            `json:"usd_to_cny"`
	DisplayCurrency string             `json:"display_currency"`
	Models          []ModelPricingRule `json:"models"`
}

type UsageBudgetSettings struct {
	DailyCostLimitUSD    float64 `json:"daily_cost_limit_usd"`
	DailyCloudASRMinutes float64 `json:"daily_cloud_asr_minutes"`
	// OverrideDate holds the server-local YYYY-MM-DD for which the user manually
	// resumed paid cloud dispatching despite exceeding the soft daily cap.
	OverrideDate string `json:"override_date,omitempty"`
}

// BudgetDecision is returned by budget guard checks across pipeline workers
// and future on-demand features (#92 relisten/digest).
type BudgetDecision struct {
	Blocked              bool      `json:"blocked"`
	Reason               string    `json:"reason,omitempty"`
	Message              string    `json:"message,omitempty"`
	ResumeAt             time.Time `json:"resume_at,omitzero"`
	TodayPaidCostUSD     float64   `json:"today_paid_cost_usd"`
	DailyCostLimitUSD    float64   `json:"daily_cost_limit_usd"`
	TodayCloudASRMs      int64     `json:"today_cloud_asr_ms"`
	DailyCloudASRMinutes float64   `json:"daily_cloud_asr_minutes"`
}

type UsageSummaryAgg struct {
	Calls                int64
	OKCalls              int64
	ErrorCalls           int64
	AudioDurationMs      int64
	CloudASRMs           int64
	CloudAudioRefineMs   int64
	InputTokens          int64
	AudioInputTokens     int64
	OutputTokens         int64
	ReasoningTokens      int64
	CachedTokens         int64
	AvgLatencyMs         int64
	EstimatedCostUSD     float64
	CloudCalls            int64
	CloudOKCalls          int64
	CloudErrorCalls       int64
	CloudAvgLatencyMs     int64
	CloudInputTokens      int64
	CloudAudioInputTokens int64
	CloudOutputTokens     int64
	CloudReasoningTokens  int64
	CloudCachedTokens     int64
	LocalCalls            int64
	LocalOKCalls         int64
	LocalErrorCalls      int64
	LocalAvgLatencyMs    int64
	LocalAudioDurationMs int64
}

type UsageBreakdownRow struct {
	Stage              string
	Provider           string
	Model              string
	Calls              int64
	OKCalls            int64
	ErrorCalls         int64
	CloudCalls         int64
	LocalCalls         int64
	ZeroCostCloudCalls int64
	AudioDurationMs    int64
	InputTokens        int64
	AudioInputTokens   int64
	OutputTokens       int64
	ReasoningTokens    int64
	CachedTokens       int64
	AvgLatencyMs       int64
	EstimatedCostUSD   float64
}

type UsageDailyPoint struct {
	Date             string  `json:"date"`
	Calls            int64   `json:"calls"`
	OKCalls          int64   `json:"ok_calls"`
	ErrorCalls       int64   `json:"error_calls"`
	AudioDurationMs  int64   `json:"audio_duration_ms"`
	TotalTokens      int64   `json:"total_tokens"`
	EstimatedCostUSD float64 `json:"estimated_cost_usd"`
	CloudCalls       int64   `json:"cloud_calls"`
	LocalCalls       int64   `json:"local_calls"`
	CloudTokens      int64   `json:"cloud_tokens"`
	CloudCostUSD     float64 `json:"cloud_cost_usd"`
	CloudAudioMs     int64   `json:"cloud_audio_ms"`
	LocalAudioMs     int64   `json:"local_audio_ms"`
}

type DailyPaidUsage struct {
	EstimatedCostUSD float64
	CloudASRMs       int64
}

func nullableText(v string) any {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return nil
	}
	return trimmed
}

func sanitizeNonNegInt64(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

func sanitizeNonNegFloat(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func (s *Store) InsertUsageEvent(ctx context.Context, ev UsageEvent) (UsageEvent, error) {
	stage := strings.ToLower(strings.TrimSpace(ev.Stage))
	if !IsValidUsageStage(stage) {
		return UsageEvent{}, &ValidationError{Msg: fmt.Sprintf("invalid usage stage %q", ev.Stage)}
	}
	ev.Stage = stage
	ev.Status = NormalizeUsageStatus(ev.Status)
	ev.Provider = strings.TrimSpace(ev.Provider)
	ev.Model = strings.TrimSpace(ev.Model)
	ev.SessionID = strings.TrimSpace(ev.SessionID)
	ev.JobID = strings.TrimSpace(ev.JobID)
	ev.ErrorCode = strings.TrimSpace(ev.ErrorCode)
	ev.AudioDurationMs = sanitizeNonNegInt64(ev.AudioDurationMs)
	ev.InputTokens = sanitizeNonNegInt64(ev.InputTokens)
	ev.AudioInputTokens = sanitizeNonNegInt64(ev.AudioInputTokens)
	ev.OutputTokens = sanitizeNonNegInt64(ev.OutputTokens)
	ev.ReasoningTokens = sanitizeNonNegInt64(ev.ReasoningTokens)
	ev.CachedTokens = sanitizeNonNegInt64(ev.CachedTokens)
	ev.LatencyMs = sanitizeNonNegInt64(ev.LatencyMs)
	ev.EstimatedCostUSD = sanitizeNonNegFloat(ev.EstimatedCostUSD)

	if strings.TrimSpace(ev.ID) == "" {
		ev.ID = uuid.NewV7().String()
	}
	if ts, ok := parseTimestamp(ev.CreatedAt); ok {
		ev.CreatedAt = FormatTimestamp(ts)
	} else {
		ev.CreatedAt = FormatTimestamp(time.Now().UTC())
	}

	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO usage_events (
				id, created_at, session_id, job_id, stage, provider, model,
				audio_duration_ms, input_tokens, audio_input_tokens,
				output_tokens, reasoning_tokens, cached_tokens,
				latency_ms, status, error_code, estimated_cost_usd
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			ev.ID,
			ev.CreatedAt,
			nullableText(ev.SessionID),
			nullableText(ev.JobID),
			ev.Stage,
			ev.Provider,
			ev.Model,
			ev.AudioDurationMs,
			ev.InputTokens,
			ev.AudioInputTokens,
			ev.OutputTokens,
			ev.ReasoningTokens,
			ev.CachedTokens,
			ev.LatencyMs,
			ev.Status,
			ev.ErrorCode,
			ev.EstimatedCostUSD,
		)
		return err
	}); err != nil {
		return UsageEvent{}, fmt.Errorf("insert usage event: %w", err)
	}
	return ev, nil
}

// PruneOldUsageEvents deletes usage_events older than retentionDays (default 180).
func (s *Store) PruneOldUsageEvents(ctx context.Context, retentionDays int, now time.Time) (int64, error) {
	if retentionDays <= 0 {
		retentionDays = DefaultUsageRetentionDays
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := FormatTimestamp(now.UTC().AddDate(0, 0, -retentionDays))
	var deleted int64
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM usage_events WHERE created_at < ?`, cutoff)
		if err != nil {
			return err
		}
		deleted, _ = res.RowsAffected()
		return nil
	}); err != nil {
		return 0, fmt.Errorf("prune old usage events: %w", err)
	}
	return deleted, nil
}

func buildUsageTimeWhere(from, to string) (string, []any) {
	var (
		clauses []string
		args    []any
	)
	if f := strings.TrimSpace(from); f != "" {
		clauses = append(clauses, "created_at >= ?")
		args = append(args, f)
	}
	if t := strings.TrimSpace(to); t != "" {
		clauses = append(clauses, "created_at < ?")
		args = append(args, t)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

func (s *Store) SummarizeUsage(ctx context.Context, from, to string) (UsageSummaryAgg, error) {
	where, args := buildUsageTimeWhere(from, to)
	var (
		out             UsageSummaryAgg
		avgLatency      float64
		cloudAvgLatency float64
		localAvgLatency float64
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status != 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(audio_duration_ms), 0),
			COALESCE(SUM(CASE WHEN stage = 'asr' AND provider != 'local_infer' AND status = 'ok' THEN audio_duration_ms ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN stage IN ('audio_refine', 'relisten') AND provider != 'local_infer' AND status = 'ok' THEN audio_duration_ms ELSE 0 END), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(audio_input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(AVG(latency_ms), 0),
			COALESCE(SUM(estimated_cost_usd), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' AND status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' AND status != 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(AVG(CASE WHEN provider != 'local_infer' THEN latency_ms END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN input_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN audio_input_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN output_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN reasoning_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN cached_tokens ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider = 'local_infer' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider = 'local_infer' AND status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider = 'local_infer' AND status != 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(AVG(CASE WHEN provider = 'local_infer' THEN latency_ms END), 0),
			COALESCE(SUM(CASE WHEN provider = 'local_infer' THEN audio_duration_ms ELSE 0 END), 0)
		FROM usage_events`+where, args...,
	).Scan(
		&out.Calls,
		&out.OKCalls,
		&out.ErrorCalls,
		&out.AudioDurationMs,
		&out.CloudASRMs,
		&out.CloudAudioRefineMs,
		&out.InputTokens,
		&out.AudioInputTokens,
		&out.OutputTokens,
		&out.ReasoningTokens,
		&out.CachedTokens,
		&avgLatency,
		&out.EstimatedCostUSD,
		&out.CloudCalls,
		&out.CloudOKCalls,
		&out.CloudErrorCalls,
		&cloudAvgLatency,
		&out.CloudInputTokens,
		&out.CloudAudioInputTokens,
		&out.CloudOutputTokens,
		&out.CloudReasoningTokens,
		&out.CloudCachedTokens,
		&out.LocalCalls,
		&out.LocalOKCalls,
		&out.LocalErrorCalls,
		&localAvgLatency,
		&out.LocalAudioDurationMs,
	)
	if err != nil {
		return UsageSummaryAgg{}, fmt.Errorf("summarize usage events: %w", err)
	}
	out.AvgLatencyMs = int64(math.Round(avgLatency))
	out.CloudAvgLatencyMs = int64(math.Round(cloudAvgLatency))
	out.LocalAvgLatencyMs = int64(math.Round(localAvgLatency))
	return out, nil
}

func (s *Store) AggregateUsageByStage(ctx context.Context, from, to string) ([]UsageBreakdownRow, error) {
	where, args := buildUsageTimeWhere(from, to)
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			stage,
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status != 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider = 'local_infer' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' AND estimated_cost_usd <= 0 AND (status = 'ok' OR input_tokens + audio_input_tokens + output_tokens + reasoning_tokens > 0) THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(audio_duration_ms), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(audio_input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(AVG(latency_ms), 0),
			COALESCE(SUM(estimated_cost_usd), 0)
		FROM usage_events`+where+`
		GROUP BY stage
		ORDER BY SUM(estimated_cost_usd) DESC, SUM(input_tokens + audio_input_tokens + output_tokens + reasoning_tokens) DESC, COUNT(*) DESC, stage ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregate usage by stage: %w", err)
	}
	defer rows.Close()

	out := make([]UsageBreakdownRow, 0, 8)
	for rows.Next() {
		var (
			r          UsageBreakdownRow
			avgLatency float64
		)
		if err := rows.Scan(
			&r.Stage,
			&r.Calls,
			&r.OKCalls,
			&r.ErrorCalls,
			&r.CloudCalls,
			&r.LocalCalls,
			&r.ZeroCostCloudCalls,
			&r.AudioDurationMs,
			&r.InputTokens,
			&r.AudioInputTokens,
			&r.OutputTokens,
			&r.ReasoningTokens,
			&r.CachedTokens,
			&avgLatency,
			&r.EstimatedCostUSD,
		); err != nil {
			return nil, fmt.Errorf("scan usage stage row: %w", err)
		}
		r.AvgLatencyMs = int64(math.Round(avgLatency))
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage stage rows: %w", err)
	}
	return out, nil
}

func (s *Store) AggregateUsageByModel(ctx context.Context, from, to string) ([]UsageBreakdownRow, error) {
	where, args := buildUsageTimeWhere(from, to)
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			provider,
			model,
			COUNT(*),
			COALESCE(SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN status != 'ok' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider = 'local_infer' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN provider != 'local_infer' AND estimated_cost_usd <= 0 AND (status = 'ok' OR input_tokens + audio_input_tokens + output_tokens + reasoning_tokens > 0) THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(audio_duration_ms), 0),
			COALESCE(SUM(input_tokens), 0),
			COALESCE(SUM(audio_input_tokens), 0),
			COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(reasoning_tokens), 0),
			COALESCE(SUM(cached_tokens), 0),
			COALESCE(AVG(latency_ms), 0),
			COALESCE(SUM(estimated_cost_usd), 0)
		FROM usage_events`+where+`
		GROUP BY provider, model
		ORDER BY CASE WHEN provider = 'local_infer' THEN 1 ELSE 0 END ASC,
			SUM(estimated_cost_usd) DESC,
			SUM(input_tokens + audio_input_tokens + output_tokens + reasoning_tokens) DESC,
			COUNT(*) DESC,
			provider ASC,
			model ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregate usage by model: %w", err)
	}
	defer rows.Close()

	out := make([]UsageBreakdownRow, 0, 16)
	for rows.Next() {
		var (
			r          UsageBreakdownRow
			avgLatency float64
		)
		if err := rows.Scan(
			&r.Provider,
			&r.Model,
			&r.Calls,
			&r.OKCalls,
			&r.ErrorCalls,
			&r.CloudCalls,
			&r.LocalCalls,
			&r.ZeroCostCloudCalls,
			&r.AudioDurationMs,
			&r.InputTokens,
			&r.AudioInputTokens,
			&r.OutputTokens,
			&r.ReasoningTokens,
			&r.CachedTokens,
			&avgLatency,
			&r.EstimatedCostUSD,
		); err != nil {
			return nil, fmt.Errorf("scan usage model row: %w", err)
		}
		r.AvgLatencyMs = int64(math.Round(avgLatency))
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage model rows: %w", err)
	}
	return out, nil
}

// AggregateUsageDaily buckets usage events into server-local calendar days.
// Deliberate simplification: bucketing in Go avoids SQLite timezone/DST limits
// and stays fast (<5ms) at personal single-user volume (180-day rolling retention).
func (s *Store) AggregateUsageDaily(ctx context.Context, from, to string, loc *time.Location) ([]UsageDailyPoint, error) {
	if loc == nil {
		loc = time.UTC
	}
	where, args := buildUsageTimeWhere(from, to)
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			created_at,
			provider,
			status,
			audio_duration_ms,
			input_tokens + audio_input_tokens + output_tokens + reasoning_tokens,
			estimated_cost_usd
		FROM usage_events`+where+`
		ORDER BY created_at ASC
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("query usage events for daily trend: %w", err)
	}
	defer rows.Close()

	byDay := make(map[string]*UsageDailyPoint)
	for rows.Next() {
		var (
			createdAt string
			provider  string
			status    string
			audioMs   int64
			tokens    int64
			costUSD   float64
		)
		if err := rows.Scan(&createdAt, &provider, &status, &audioMs, &tokens, &costUSD); err != nil {
			return nil, fmt.Errorf("scan usage daily row: %w", err)
		}
		ts, ok := parseTimestamp(createdAt)
		if !ok {
			continue
		}
		dayKey := ts.In(loc).Format("2006-01-02")
		pt, exists := byDay[dayKey]
		if !exists {
			pt = &UsageDailyPoint{Date: dayKey}
			byDay[dayKey] = pt
		}
		pt.Calls++
		if status == UsageStatusOK {
			pt.OKCalls++
		} else {
			pt.ErrorCalls++
		}
		pt.AudioDurationMs += audioMs
		pt.TotalTokens += tokens
		pt.EstimatedCostUSD += costUSD
		if strings.EqualFold(strings.TrimSpace(provider), "local_infer") {
			pt.LocalCalls++
			pt.LocalAudioMs += audioMs
		} else {
			pt.CloudCalls++
			pt.CloudTokens += tokens
			pt.CloudCostUSD += costUSD
			pt.CloudAudioMs += audioMs
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage daily rows: %w", err)
	}

	keys := make([]string, 0, len(byDay))
	for k := range byDay {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]UsageDailyPoint, 0, len(keys))
	for _, k := range keys {
		out = append(out, *byDay[k])
	}
	return out, nil
}

func scanUsageEvent(scanner interface{ Scan(...any) error }) (UsageEvent, error) {
	var (
		ev        UsageEvent
		sessionID sql.NullString
		jobID     sql.NullString
	)
	if err := scanner.Scan(
		&ev.ID,
		&ev.CreatedAt,
		&sessionID,
		&jobID,
		&ev.Stage,
		&ev.Provider,
		&ev.Model,
		&ev.AudioDurationMs,
		&ev.InputTokens,
		&ev.AudioInputTokens,
		&ev.OutputTokens,
		&ev.ReasoningTokens,
		&ev.CachedTokens,
		&ev.LatencyMs,
		&ev.Status,
		&ev.ErrorCode,
		&ev.EstimatedCostUSD,
	); err != nil {
		return UsageEvent{}, err
	}
	if sessionID.Valid {
		ev.SessionID = sessionID.String
	}
	if jobID.Valid {
		ev.JobID = jobID.String
	}
	return ev, nil
}

func (s *Store) ListRecentUsageFailures(ctx context.Context, from, to string, limit int) ([]UsageEvent, error) {
	if limit <= 0 {
		limit = 15
	}
	limit = min(limit, 100)
	where, args := buildUsageTimeWhere(from, to)
	if where == "" {
		where = " WHERE status != 'ok'"
	} else {
		where += " AND status != 'ok'"
	}
	args = append(args, limit)
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			id, created_at, session_id, job_id, stage, provider, model,
			audio_duration_ms, input_tokens, audio_input_tokens,
			output_tokens, reasoning_tokens, cached_tokens,
			latency_ms, status, error_code, estimated_cost_usd
		FROM usage_events`+where+`
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list recent usage failures: %w", err)
	}
	defer rows.Close()

	out := make([]UsageEvent, 0, min(limit, 16))
	for rows.Next() {
		ev, err := scanUsageEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan usage failure row: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage failures: %w", err)
	}
	return out, nil
}

func (s *Store) ListSlowestUsageEvents(ctx context.Context, from, to string, limit int) ([]UsageEvent, error) {
	return s.listSlowestUsageEventsScoped(ctx, from, to, "", limit)
}

func (s *Store) ListSlowestCloudUsageEvents(ctx context.Context, from, to string, limit int) ([]UsageEvent, error) {
	return s.listSlowestUsageEventsScoped(ctx, from, to, "cloud", limit)
}

func (s *Store) listSlowestUsageEventsScoped(ctx context.Context, from, to, scope string, limit int) ([]UsageEvent, error) {
	if limit <= 0 {
		limit = 15
	}
	limit = min(limit, 100)
	where, args := buildUsageTimeWhere(from, to)
	if scope == "cloud" {
		if where == "" {
			where = " WHERE provider != 'local_infer'"
		} else {
			where += " AND provider != 'local_infer'"
		}
	}
	args = append(args, limit)
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			id, created_at, session_id, job_id, stage, provider, model,
			audio_duration_ms, input_tokens, audio_input_tokens,
			output_tokens, reasoning_tokens, cached_tokens,
			latency_ms, status, error_code, estimated_cost_usd
		FROM usage_events`+where+`
		ORDER BY latency_ms DESC, created_at DESC, id DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list slowest usage events: %w", err)
	}
	defer rows.Close()

	out := make([]UsageEvent, 0, min(limit, 16))
	for rows.Next() {
		ev, err := scanUsageEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan slowest usage row: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate slowest usage rows: %w", err)
	}
	return out, nil
}

func (s *Store) ListRecentCloudUsageEvents(ctx context.Context, from, to string, limit int) ([]UsageEvent, error) {
	if limit <= 0 {
		limit = 25
	}
	limit = min(limit, 100)
	where, args := buildUsageTimeWhere(from, to)
	if where == "" {
		where = " WHERE provider != 'local_infer'"
	} else {
		where += " AND provider != 'local_infer'"
	}
	args = append(args, limit)
	rows, err := s.reader.QueryContext(ctx, `
		SELECT
			id, created_at, session_id, job_id, stage, provider, model,
			audio_duration_ms, input_tokens, audio_input_tokens,
			output_tokens, reasoning_tokens, cached_tokens,
			latency_ms, status, error_code, estimated_cost_usd
		FROM usage_events`+where+`
		ORDER BY created_at DESC, id DESC
		LIMIT ?
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list recent cloud usage events: %w", err)
	}
	defer rows.Close()

	out := make([]UsageEvent, 0, min(limit, 25))
	for rows.Next() {
		ev, err := scanUsageEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan recent cloud usage row: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent cloud usage rows: %w", err)
	}
	return out, nil
}

func (s *Store) ListUsageEventsForRecalc(ctx context.Context, onlyZeroCostPaid bool) ([]UsageEvent, error) {
	query := `
		SELECT
			id, created_at, session_id, job_id, stage, provider, model,
			audio_duration_ms, input_tokens, audio_input_tokens,
			output_tokens, reasoning_tokens, cached_tokens,
			latency_ms, status, error_code, estimated_cost_usd
		FROM usage_events`
	if onlyZeroCostPaid {
		query += ` WHERE provider != 'local_infer' AND estimated_cost_usd <= 0`
	}
	query += ` ORDER BY created_at ASC, id ASC`
	rows, err := s.reader.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list usage events for recalc: %w", err)
	}
	defer rows.Close()

	var out []UsageEvent
	for rows.Next() {
		ev, err := scanUsageEvent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan usage event for recalc: %w", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate usage events for recalc: %w", err)
	}
	return out, nil
}

func (s *Store) UpdateUsageEventCostsBatch(ctx context.Context, updates map[string]float64) (int64, error) {
	if len(updates) == 0 {
		return 0, nil
	}
	var updated int64
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE usage_events SET estimated_cost_usd = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for id, cost := range updates {
			res, err := stmt.ExecContext(ctx, sanitizeNonNegFloat(cost), id)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			updated += n
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("update usage event costs batch: %w", err)
	}
	return updated, nil
}

// GetDailyPaidUsage aggregates paid cloud spend and cloud ASR audio duration in [dayStart, dayEnd).
func (s *Store) GetDailyPaidUsage(ctx context.Context, dayStart, dayEnd time.Time) (DailyPaidUsage, error) {
	fromStr := FormatTimestamp(dayStart.UTC())
	toStr := FormatTimestamp(dayEnd.UTC())
	var out DailyPaidUsage
	err := s.reader.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE WHEN provider != 'local_infer' THEN estimated_cost_usd ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN stage = 'asr' AND provider != 'local_infer' AND status = 'ok' THEN audio_duration_ms ELSE 0 END), 0)
		FROM usage_events
		WHERE created_at >= ? AND created_at < ?
	`, fromStr, toStr).Scan(&out.EstimatedCostUSD, &out.CloudASRMs)
	if err != nil {
		return DailyPaidUsage{}, fmt.Errorf("get daily paid usage: %w", err)
	}
	return out, nil
}

func (s *Store) GetUsagePricingSettings(ctx context.Context) (UsagePricingSettings, string, bool, error) {
	var (
		rawJSON   string
		updatedAt string
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT value_json, updated_at
		FROM runtime_settings
		WHERE key = ?
	`, RuntimeSettingsKeyUsagePricing).Scan(&rawJSON, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return UsagePricingSettings{}, "", false, nil
		}
		return UsagePricingSettings{}, "", false, fmt.Errorf("load usage pricing settings: %w", err)
	}
	var out UsagePricingSettings
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &out); err != nil {
			return UsagePricingSettings{}, "", false, fmt.Errorf("decode usage pricing settings: %w", err)
		}
	}
	return out, updatedAt, true, nil
}

func (s *Store) SaveUsagePricingSettings(ctx context.Context, settings UsagePricingSettings, now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("encode usage pricing settings: %w", err)
	}
	nowStr := FormatTimestamp(now.UTC())
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO runtime_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`, RuntimeSettingsKeyUsagePricing, string(raw), nowStr)
		return err
	}); err != nil {
		return "", fmt.Errorf("save usage pricing settings: %w", err)
	}
	return nowStr, nil
}

func (s *Store) GetUsageBudgetSettings(ctx context.Context) (UsageBudgetSettings, string, bool, error) {
	var (
		rawJSON   string
		updatedAt string
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT value_json, updated_at
		FROM runtime_settings
		WHERE key = ?
	`, RuntimeSettingsKeyUsageBudget).Scan(&rawJSON, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return UsageBudgetSettings{}, "", false, nil
		}
		return UsageBudgetSettings{}, "", false, fmt.Errorf("load usage budget settings: %w", err)
	}
	var out UsageBudgetSettings
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &out); err != nil {
			return UsageBudgetSettings{}, "", false, fmt.Errorf("decode usage budget settings: %w", err)
		}
	}
	return out, updatedAt, true, nil
}

func (s *Store) SaveUsageBudgetSettings(ctx context.Context, settings UsageBudgetSettings, now time.Time) (string, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("encode usage budget settings: %w", err)
	}
	nowStr := FormatTimestamp(now.UTC())
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO runtime_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`, RuntimeSettingsKeyUsageBudget, string(raw), nowStr)
		return err
	}); err != nil {
		return "", fmt.Errorf("save usage budget settings: %w", err)
	}
	return nowStr, nil
}

func (s *Store) GetModelsDevPricingCache(ctx context.Context) (ModelsDevPricingCache, bool, error) {
	var rawJSON string
	err := s.reader.QueryRowContext(ctx, `
		SELECT value_json
		FROM runtime_settings
		WHERE key = ?
	`, RuntimeSettingsKeyModelsDevPricing).Scan(&rawJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ModelsDevPricingCache{}, false, nil
		}
		return ModelsDevPricingCache{}, false, fmt.Errorf("load models.dev pricing cache: %w", err)
	}
	var out ModelsDevPricingCache
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &out); err != nil {
			return ModelsDevPricingCache{}, false, fmt.Errorf("decode models.dev pricing cache: %w", err)
		}
	}
	if out.Models == nil {
		out.Models = make(map[string]ModelsDevPriceEntry)
	}
	return out, true, nil
}

func (s *Store) SaveModelsDevPricingCache(ctx context.Context, cache ModelsDevPricingCache, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	raw, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("encode models.dev pricing cache: %w", err)
	}
	nowStr := FormatTimestamp(now.UTC())
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO runtime_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`, RuntimeSettingsKeyModelsDevPricing, string(raw), nowStr)
		return err
	}); err != nil {
		return fmt.Errorf("save models.dev pricing cache: %w", err)
	}
	return nil
}
