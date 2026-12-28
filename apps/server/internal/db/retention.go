package db

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"
)

const (
	RuntimeSettingsKeyRetention = "retention"
	ProtectedAudioTag           = "keep_audio"
	DefaultRetentionCronExpr    = "0 3 * * *"

	PresetRuleConversation90d   = "preset_conversation_90d"
	PresetRuleUnparticipated30d = "preset_unparticipated_30d"
	PresetRuleMeeting180d       = "preset_meeting_180d"
)

type RetentionRule struct {
	ID                      string   `json:"id"`
	Name                    string   `json:"name"`
	Enabled                 bool     `json:"enabled"`
	Priority                int      `json:"priority"`
	OlderThanDays           int      `json:"older_than_days"`
	Kinds                   []string `json:"kinds"`
	SourceTypes             []string `json:"source_types"`
	OnlySelfNotParticipated bool     `json:"only_self_not_participated"`
	ExcludeTags             []string `json:"exclude_tags"`
	Expr                    string   `json:"expr,omitempty"`
	IsPreset                bool     `json:"is_preset,omitzero"`
	CreatedAt               string   `json:"created_at"`
	UpdatedAt               string   `json:"updated_at"`
}

type RetentionScheduleConfig struct {
	Enabled             bool   `json:"enabled"`
	CronExpr            string `json:"cron_expr"`
	PresetsSeeded       bool   `json:"presets_seeded,omitempty"`
	LastRunAt           string `json:"last_run_at,omitempty"`
	LastRunTrigger      string `json:"last_run_trigger,omitempty"`
	LastRunSessions     int    `json:"last_run_sessions,omitzero"`
	LastRunFilesDeleted int    `json:"last_run_files_deleted,omitzero"`
	LastRunBytesFreed   int64  `json:"last_run_bytes_freed,omitzero"`
	LastRunFilesSkipped int    `json:"last_run_files_skipped,omitzero"`
	LastRunError        string `json:"last_run_error,omitempty"`
}

func DefaultRetentionScheduleConfig() RetentionScheduleConfig {
	return RetentionScheduleConfig{
		Enabled:  false,
		CronExpr: DefaultRetentionCronExpr,
	}
}

func DefaultRetentionPresetRules(nowStr string) []RetentionRule {
	return []RetentionRule{
		{
			ID:                      PresetRuleConversation90d,
			Name:                    "90 天前普通对话删原声留文字",
			Enabled:                 false,
			Priority:                10,
			OlderThanDays:           90,
			Kinds:                   []string{SessionKindConversation},
			SourceTypes:             []string{},
			OnlySelfNotParticipated: false,
			ExcludeTags:             []string{ProtectedAudioTag},
			IsPreset:                true,
			CreatedAt:               nowStr,
			UpdatedAt:               nowStr,
		},
		{
			ID:                      PresetRuleUnparticipated30d,
			Name:                    "30 天前我未参与对话删原声",
			Enabled:                 false,
			Priority:                20,
			OlderThanDays:           30,
			Kinds:                   []string{},
			SourceTypes:             []string{},
			OnlySelfNotParticipated: true,
			ExcludeTags:             []string{ProtectedAudioTag},
			IsPreset:                true,
			CreatedAt:               nowStr,
			UpdatedAt:               nowStr,
		},
		{
			ID:                      PresetRuleMeeting180d,
			Name:                    "180 天前会议删原声留文字",
			Enabled:                 false,
			Priority:                30,
			OlderThanDays:           180,
			Kinds:                   []string{SessionKindMeeting},
			SourceTypes:             []string{},
			OnlySelfNotParticipated: false,
			ExcludeTags:             []string{ProtectedAudioTag},
			IsPreset:                true,
			CreatedAt:               nowStr,
			UpdatedAt:               nowStr,
		},
	}
}

func (s *Store) GetRetentionScheduleConfig(ctx context.Context) (RetentionScheduleConfig, bool, error) {
	var rawJSON string
	err := s.reader.QueryRowContext(ctx, `
		SELECT value_json
		FROM runtime_settings
		WHERE key = ?
	`, RuntimeSettingsKeyRetention).Scan(&rawJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DefaultRetentionScheduleConfig(), false, nil
		}
		return RetentionScheduleConfig{}, false, fmt.Errorf("load retention schedule config: %w", err)
	}
	cfg := DefaultRetentionScheduleConfig()
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &cfg); err != nil {
			return RetentionScheduleConfig{}, false, fmt.Errorf("decode retention schedule config: %w", err)
		}
	}
	if strings.TrimSpace(cfg.CronExpr) == "" {
		cfg.CronExpr = DefaultRetentionCronExpr
	}
	return cfg, true, nil
}

func saveRetentionScheduleConfigTx(ctx context.Context, tx *sql.Tx, cfg RetentionScheduleConfig, nowStr string) error {
	if strings.TrimSpace(cfg.CronExpr) == "" {
		cfg.CronExpr = DefaultRetentionCronExpr
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode retention schedule config: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO runtime_settings (key, value_json, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET
			value_json = excluded.value_json,
			updated_at = excluded.updated_at
	`, RuntimeSettingsKeyRetention, string(raw), nowStr); err != nil {
		return fmt.Errorf("save retention schedule config: %w", err)
	}
	return nil
}

func (s *Store) SaveRetentionScheduleConfig(ctx context.Context, cfg RetentionScheduleConfig, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return saveRetentionScheduleConfigTx(ctx, tx, cfg, nowStr)
	})
}

// UpdateRetentionLastRunTx atomically updates ONLY the last_run_* fields of the
// persisted retention schedule config so concurrent config edits are not clobbered.
func (s *Store) RecordRetentionRunResult(
	ctx context.Context,
	trigger string,
	sessionsPruned int,
	filesDeleted int,
	bytesFreed int64,
	filesSkipped int,
	runErrMsg string,
	now time.Time,
) (RetentionScheduleConfig, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	var updated RetentionScheduleConfig
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		cfg := DefaultRetentionScheduleConfig()
		var rawJSON string
		if err := tx.QueryRowContext(ctx, `
			SELECT value_json FROM runtime_settings WHERE key = ?
		`, RuntimeSettingsKeyRetention).Scan(&rawJSON); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load retention config for run result: %w", err)
		} else if strings.TrimSpace(rawJSON) != "" {
			if err := json.Unmarshal([]byte(rawJSON), &cfg); err != nil {
				return fmt.Errorf("decode retention config for run result: %w", err)
			}
		}
		cfg.LastRunAt = nowStr
		cfg.LastRunTrigger = strings.TrimSpace(trigger)
		cfg.LastRunSessions = sessionsPruned
		cfg.LastRunFilesDeleted = filesDeleted
		cfg.LastRunBytesFreed = bytesFreed
		cfg.LastRunFilesSkipped = filesSkipped
		cfg.LastRunError = strings.TrimSpace(runErrMsg)
		if err := saveRetentionScheduleConfigTx(ctx, tx, cfg, nowStr); err != nil {
			return err
		}
		updated = cfg
		return nil
	})
	if err != nil {
		return RetentionScheduleConfig{}, err
	}
	return updated, nil
}

// EnsureRetentionPresets idempotently seeds the built-in disabled preset rules
// on first use without overwriting or resurrecting user-edited/deleted rules.
func (s *Store) EnsureRetentionPresets(ctx context.Context, now time.Time) (RetentionScheduleConfig, error) {
	cfg, ok, err := s.GetRetentionScheduleConfig(ctx)
	if err != nil {
		return RetentionScheduleConfig{}, err
	}
	if ok && cfg.PresetsSeeded {
		return cfg, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())

	var out RetentionScheduleConfig
	err = s.WriteTx(ctx, func(tx *sql.Tx) error {
		cur := DefaultRetentionScheduleConfig()
		var rawJSON string
		if err := tx.QueryRowContext(ctx, `
			SELECT value_json FROM runtime_settings WHERE key = ?
		`, RuntimeSettingsKeyRetention).Scan(&rawJSON); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load retention config in tx: %w", err)
		} else if strings.TrimSpace(rawJSON) != "" {
			if err := json.Unmarshal([]byte(rawJSON), &cur); err != nil {
				return fmt.Errorf("decode retention config in tx: %w", err)
			}
		}
		if cur.PresetsSeeded {
			out = cur
			return nil
		}

		var existingCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM audio_retention_rules`).Scan(&existingCount); err != nil {
			return fmt.Errorf("count audio_retention_rules: %w", err)
		}
		if existingCount == 0 {
			for _, preset := range DefaultRetentionPresetRules(nowStr) {
				if err := upsertRetentionRuleTx(ctx, tx, preset); err != nil {
					return err
				}
			}
		}
		cur.PresetsSeeded = true
		if err := saveRetentionScheduleConfigTx(ctx, tx, cur, nowStr); err != nil {
			return err
		}
		out = cur
		return nil
	})
	if err != nil {
		return RetentionScheduleConfig{}, err
	}
	return out, nil
}

func scanRetentionRule(row interface{ Scan(...any) error }) (RetentionRule, error) {
	var (
		r               RetentionRule
		enabledInt      int
		kindsJSON       string
		sourceTypesJSON string
		onlyUnpartInt   int
		excludeTagsJSON string
		isPresetInt     int
	)
	if err := row.Scan(
		&r.ID, &r.Name, &enabledInt, &r.Priority, &r.OlderThanDays,
		&kindsJSON, &sourceTypesJSON, &onlyUnpartInt, &excludeTagsJSON,
		&r.Expr, &isPresetInt, &r.CreatedAt, &r.UpdatedAt,
	); err != nil {
		return RetentionRule{}, err
	}
	r.Enabled = enabledInt != 0
	r.OnlySelfNotParticipated = onlyUnpartInt != 0
	r.IsPreset = isPresetInt != 0
	r.Kinds = decodeStringSliceJSON(kindsJSON)
	r.SourceTypes = decodeStringSliceJSON(sourceTypesJSON)
	r.ExcludeTags = decodeStringSliceJSON(excludeTagsJSON)
	return r, nil
}

func decodeStringSliceJSON(raw string) []string {
	var out []string
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out)
	}
	if out == nil {
		return []string{}
	}
	return out
}

func (s *Store) ListRetentionRules(ctx context.Context) ([]RetentionRule, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, name, enabled, priority, older_than_days,
		       kinds_json, source_types_json, only_self_not_participated,
		       exclude_tags_json, expr, is_preset, created_at, updated_at
		FROM audio_retention_rules
		ORDER BY priority ASC, created_at ASC, id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("list audio_retention_rules: %w", err)
	}
	defer rows.Close()

	out := make([]RetentionRule, 0, 8)
	for rows.Next() {
		r, err := scanRetentionRule(rows)
		if err != nil {
			return nil, fmt.Errorf("scan audio_retention_rule: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audio_retention_rules: %w", err)
	}
	return out, nil
}

func (s *Store) GetRetentionRule(ctx context.Context, ruleID string) (RetentionRule, error) {
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
		return RetentionRule{}, &ValidationError{Msg: "rule_id is required"}
	}
	r, err := scanRetentionRule(s.reader.QueryRowContext(ctx, `
		SELECT id, name, enabled, priority, older_than_days,
		       kinds_json, source_types_json, only_self_not_participated,
		       exclude_tags_json, expr, is_preset, created_at, updated_at
		FROM audio_retention_rules
		WHERE id = ?
	`, ruleID))
	if err != nil {
		return RetentionRule{}, err
	}
	return r, nil
}

func upsertRetentionRuleTx(ctx context.Context, tx *sql.Tx, r RetentionRule) error {
	kinds := r.Kinds
	if kinds == nil {
		kinds = []string{}
	}
	sourceTypes := r.SourceTypes
	if sourceTypes == nil {
		sourceTypes = []string{}
	}
	excludeTags := r.ExcludeTags
	if excludeTags == nil {
		excludeTags = []string{}
	}
	kindsRaw, err := json.Marshal(kinds)
	if err != nil {
		return fmt.Errorf("marshal rule kinds: %w", err)
	}
	sourcesRaw, err := json.Marshal(sourceTypes)
	if err != nil {
		return fmt.Errorf("marshal rule source_types: %w", err)
	}
	tagsRaw, err := json.Marshal(excludeTags)
	if err != nil {
		return fmt.Errorf("marshal rule exclude_tags: %w", err)
	}

	enabledInt := 0
	if r.Enabled {
		enabledInt = 1
	}
	unpartInt := 0
	if r.OnlySelfNotParticipated {
		unpartInt = 1
	}
	presetInt := 0
	if r.IsPreset {
		presetInt = 1
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO audio_retention_rules (
			id, name, enabled, priority, older_than_days,
			kinds_json, source_types_json, only_self_not_participated,
			exclude_tags_json, expr, is_preset, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			enabled = excluded.enabled,
			priority = excluded.priority,
			older_than_days = excluded.older_than_days,
			kinds_json = excluded.kinds_json,
			source_types_json = excluded.source_types_json,
			only_self_not_participated = excluded.only_self_not_participated,
			exclude_tags_json = excluded.exclude_tags_json,
			expr = excluded.expr,
			updated_at = excluded.updated_at
	`, r.ID, r.Name, enabledInt, r.Priority, r.OlderThanDays,
		string(kindsRaw), string(sourcesRaw), unpartInt,
		string(tagsRaw), r.Expr, presetInt, r.CreatedAt, r.UpdatedAt); err != nil {
		return fmt.Errorf("upsert audio_retention_rule %s: %w", r.ID, err)
	}
	return nil
}

func (s *Store) UpsertRetentionRule(ctx context.Context, r RetentionRule, now time.Time) (RetentionRule, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())

	r.ID = strings.TrimSpace(r.ID)
	if r.ID == "" {
		r.ID = uuid.NewV7().String()
	}
	if r.CreatedAt == "" {
		r.CreatedAt = nowStr
	}
	r.UpdatedAt = nowStr

	var saved RetentionRule
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			existingCreatedAt string
			existingPresetInt int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT created_at, is_preset FROM audio_retention_rules WHERE id = ?
		`, r.ID).Scan(&existingCreatedAt, &existingPresetInt)
		if err == nil {
			r.CreatedAt = existingCreatedAt
			r.IsPreset = existingPresetInt != 0
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check existing audio_retention_rule %s: %w", r.ID, err)
		}

		if err := upsertRetentionRuleTx(ctx, tx, r); err != nil {
			return err
		}
		saved, err = scanRetentionRule(tx.QueryRowContext(ctx, `
			SELECT id, name, enabled, priority, older_than_days,
			       kinds_json, source_types_json, only_self_not_participated,
			       exclude_tags_json, expr, is_preset, created_at, updated_at
			FROM audio_retention_rules
			WHERE id = ?
		`, r.ID))
		if err != nil {
			return fmt.Errorf("reload audio_retention_rule %s: %w", r.ID, err)
		}
		return nil
	})
	if err != nil {
		return RetentionRule{}, err
	}
	return saved, nil
}

func (s *Store) DeleteRetentionRule(ctx context.Context, ruleID string) error {
	ruleID = strings.TrimSpace(ruleID)
	if ruleID == "" {
		return &ValidationError{Msg: "rule_id is required"}
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM audio_retention_rules WHERE id = ?`, ruleID)
		if err != nil {
			return fmt.Errorf("delete audio_retention_rule %s: %w", ruleID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete audio_retention_rule %s rows affected: %w", ruleID, err)
		}
		if n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
}

type RetentionCandidateAsset struct {
	StoragePath string
	ByteSize    int64
}

type RetentionCandidate struct {
	SessionID        string
	Title            string
	Kind             string
	SourceType       string
	Status           string
	StartedAt        string
	EndedAt          string
	DurationMs       int64
	SelfParticipated bool
	Tags             []string
	TagsJSON         string
	StatsJSON        string
	SelfTalkMs       int64
	PendingDrafts    int
	HasActiveJob     bool
	Assets           []RetentionCandidateAsset
}

type RetentionCandidateSnapshot struct {
	Candidates         []RetentionCandidate
	PathSessionRefs    map[string]map[string]struct{}
	ActiveRawPaths     map[string]bool
}

// LoadRetentionCandidates loads all sessions with audio_pruned = 0 along with
// their guardrail metadata and active archive path reference graph so Dry-Run
// and Run can accurately evaluate rules and estimate disk space freed.
func (s *Store) LoadRetentionCandidates(ctx context.Context) (RetentionCandidateSnapshot, error) {
	snap := RetentionCandidateSnapshot{
		Candidates:      []RetentionCandidate{},
		PathSessionRefs: make(map[string]map[string]struct{}),
		ActiveRawPaths:  make(map[string]bool),
	}

	rows, err := s.reader.QueryContext(ctx, `
		SELECT s.id, s.title, s.kind, s.source_type, s.status,
		       s.started_at, s.ended_at, s.duration_ms, s.self_participated,
		       s.tags_json, s.stats_json,
		       (SELECT COUNT(*) FROM edit_drafts d WHERE d.session_id = s.id AND d.status = 'pending_review') AS pending_drafts,
		       EXISTS(SELECT 1 FROM jobs j WHERE j.session_id = s.id AND j.status IN ('queued', 'processing')) AS has_active_job,
		       COALESCE((
		           SELECT SUM(ss.talk_duration_ms)
		           FROM session_speakers ss
		           LEFT JOIN speakers sp ON sp.id = ss.speaker_id
		           WHERE ss.session_id = s.id
		             AND (ss.speaker_label = ? OR sp.is_self = 1)
		       ), 0) AS self_speaker_talk_ms
		FROM sessions s
		WHERE s.audio_pruned = 0
		ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
	`, SelfSpeakerLabel)
	if err != nil {
		return RetentionCandidateSnapshot{}, fmt.Errorf("query retention candidate sessions: %w", err)
	}
	defer rows.Close()

	indexByID := make(map[string]int)
	for rows.Next() {
		var (
			c                RetentionCandidate
			selfPartInt      int
			tagsJSON         string
			hasActiveJobInt  int
			selfSpeakerMs    int64
		)
		if err := rows.Scan(
			&c.SessionID, &c.Title, &c.Kind, &c.SourceType, &c.Status,
			&c.StartedAt, &c.EndedAt, &c.DurationMs, &selfPartInt,
			&tagsJSON, &c.StatsJSON, &c.PendingDrafts, &hasActiveJobInt,
			&selfSpeakerMs,
		); err != nil {
			return RetentionCandidateSnapshot{}, fmt.Errorf("scan retention candidate session: %w", err)
		}
		c.SelfParticipated = selfPartInt != 0
		c.HasActiveJob = hasActiveJobInt != 0
		c.TagsJSON = tagsJSON
		c.Tags = decodeStringSliceJSON(tagsJSON)
		c.SelfTalkMs = extractSelfTalkMs(c.StatsJSON, selfSpeakerMs)
		indexByID[c.SessionID] = len(snap.Candidates)
		snap.Candidates = append(snap.Candidates, c)
	}
	if err := rows.Err(); err != nil {
		return RetentionCandidateSnapshot{}, fmt.Errorf("iterate retention candidate sessions: %w", err)
	}

	assetRows, err := s.reader.QueryContext(ctx, `
		SELECT session_id, storage_path, byte_size
		FROM audio_assets
		WHERE audio_pruned = 0 AND storage_path != ''
		ORDER BY session_id ASC, storage_path ASC
	`)
	if err != nil {
		return RetentionCandidateSnapshot{}, fmt.Errorf("query active audio_assets for retention: %w", err)
	}
	defer assetRows.Close()

	for assetRows.Next() {
		var (
			sid         string
			storagePath string
			byteSize    int64
		)
		if err := assetRows.Scan(&sid, &storagePath, &byteSize); err != nil {
			return RetentionCandidateSnapshot{}, fmt.Errorf("scan active audio_asset for retention: %w", err)
		}
		refs := snap.PathSessionRefs[storagePath]
		if refs == nil {
			refs = make(map[string]struct{})
			snap.PathSessionRefs[storagePath] = refs
		}
		refs[sid] = struct{}{}

		if idx, ok := indexByID[sid]; ok {
			snap.Candidates[idx].Assets = append(snap.Candidates[idx].Assets, RetentionCandidateAsset{
				StoragePath: storagePath,
				ByteSize:    byteSize,
			})
		}
	}
	if err := assetRows.Err(); err != nil {
		return RetentionCandidateSnapshot{}, fmt.Errorf("iterate active audio_assets for retention: %w", err)
	}

	rawRows, err := s.reader.QueryContext(ctx, `
		SELECT DISTINCT storage_path
		FROM raw_recordings
		WHERE status IN ('queued', 'processing') AND storage_path != ''
	`)
	if err != nil {
		return RetentionCandidateSnapshot{}, fmt.Errorf("query active raw_recordings for retention: %w", err)
	}
	defer rawRows.Close()

	for rawRows.Next() {
		var p string
		if err := rawRows.Scan(&p); err != nil {
			return RetentionCandidateSnapshot{}, fmt.Errorf("scan active raw_recording path: %w", err)
		}
		snap.ActiveRawPaths[p] = true
	}
	if err := rawRows.Err(); err != nil {
		return RetentionCandidateSnapshot{}, fmt.Errorf("iterate active raw_recordings for retention: %w", err)
	}

	return snap, nil
}

func extractSelfTalkMs(statsJSON string, speakerFallbackMs int64) int64 {
	if strings.TrimSpace(statsJSON) != "" {
		var st struct {
			SelfTalkMs int64 `json:"self_talk_ms"`
		}
		if err := json.Unmarshal([]byte(statsJSON), &st); err == nil && st.SelfTalkMs > 0 {
			return st.SelfTalkMs
		}
	}
	return max(int64(0), speakerFallbackMs)
}

func HasAnyTagFold(tags []string, blocked []string) bool {
	if len(tags) == 0 || len(blocked) == 0 {
		return false
	}
	for _, t := range tags {
		nt := strings.ToLower(strings.TrimSpace(t))
		if nt == "" {
			continue
		}
		for _, b := range blocked {
			if nt == strings.ToLower(strings.TrimSpace(b)) {
				return true
			}
		}
	}
	return false
}

// RetentionSessionGuard carries per-session exclusion tags and an optional
// evaluated-state fingerprint so PruneSessionIDsAudioWithUnlink can atomically
// skip any session whose rule-relevant fields changed between snapshot evaluation
// and the final SQLite write transaction (even when updated_at is unchanged).
type RetentionSessionGuard struct {
	ExcludedTags     []string
	HasSnapshot      bool
	Kind             string
	SourceType       string
	SelfParticipated bool
	StartedAt        string
	EndedAt          string
	DurationMs       int64
	SelfTalkMs       int64
	TagsJSON         string
}

func retentionAgeAtLeastOneDay(now time.Time, endedAt, startedAt string) bool {
	raw := strings.TrimSpace(endedAt)
	if raw == "" {
		raw = strings.TrimSpace(startedAt)
	}
	if raw == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return false
	}
	return now.UTC().Sub(t.UTC()) >= 24*time.Hour
}

// PruneSessionIDsAudioWithUnlink atomically re-verifies all hard anti-accidental-deletion
// guardrails AND mutable rule-evaluation fields inside SQLite's immediate write transaction
// (status='done', audio_pruned=0, age>=1d, no active jobs, no pending_review drafts, no
// keep_audio or per-session excluded tag, and unchanged self_participated/kind/source_type/
// timestamps/duration/self_talk_ms/tags) before unlinking exclusive audio files safely
// while keeping all text transcripts, summaries, search chunks, and voiceprints intact.
func (s *Store) PruneSessionIDsAudioWithUnlink(
	ctx context.Context,
	sessionIDs []string,
	guardsBySession map[string]RetentionSessionGuard,
	now time.Time,
	unlinkFn func(storagePath string) (deleted bool, bytesFreed int64, err error),
) (PruneDBResult, error) {
	if len(sessionIDs) == 0 {
		return PruneDBResult{}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)

	cleaned := make([]string, 0, len(sessionIDs))
	seen := make(map[string]bool, len(sessionIDs))
	for _, raw := range sessionIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" || seen[sid] {
			continue
		}
		seen[sid] = true
		cleaned = append(cleaned, sid)
	}
	if len(cleaned) == 0 {
		return PruneDBResult{}, nil
	}
	slices.Sort(cleaned)

	var out PruneDBResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		verifiedIDs := make([]string, 0, len(cleaned))
		for _, sid := range cleaned {
			var (
				status          string
				audioPruned     int
				kind            string
				sourceType      string
				selfPartInt     int
				startedAt       string
				endedAt         string
				durationMs      int64
				tagsJSON        string
				statsJSON       string
				pendingDrafts   int
				hasActiveJobInt int
				selfSpeakerMs   int64
			)
			err := tx.QueryRowContext(ctx, `
				SELECT s.status, s.audio_pruned, s.kind, s.source_type, s.self_participated,
				       s.started_at, s.ended_at, s.duration_ms, s.tags_json, s.stats_json,
				       (SELECT COUNT(*) FROM edit_drafts d WHERE d.session_id = s.id AND d.status = 'pending_review'),
				       EXISTS(SELECT 1 FROM jobs j WHERE j.session_id = s.id AND j.status IN ('queued', 'processing')),
				       COALESCE((
				           SELECT SUM(ss.talk_duration_ms)
				           FROM session_speakers ss
				           LEFT JOIN speakers sp ON sp.id = ss.speaker_id
				           WHERE ss.session_id = s.id
				             AND (ss.speaker_label = ? OR sp.is_self = 1)
				       ), 0)
				FROM sessions s
				WHERE s.id = ?
			`, SelfSpeakerLabel, sid).Scan(
				&status, &audioPruned, &kind, &sourceType, &selfPartInt,
				&startedAt, &endedAt, &durationMs, &tagsJSON, &statsJSON,
				&pendingDrafts, &hasActiveJobInt, &selfSpeakerMs,
			)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return fmt.Errorf("verify retention session %s: %w", sid, err)
			}
			// Hard unbypassable guardrails re-checked atomically under write lock.
			if audioPruned != 0 || status != "done" || hasActiveJobInt != 0 || pendingDrafts > 0 {
				continue
			}
			if !retentionAgeAtLeastOneDay(nowUTC, endedAt, startedAt) {
				continue
			}
			tags := decodeStringSliceJSON(tagsJSON)
			blocked := []string{ProtectedAudioTag}
			guard := guardsBySession[sid]
			if len(guard.ExcludedTags) > 0 {
				blocked = append(blocked, guard.ExcludedTags...)
			}
			if HasAnyTagFold(tags, blocked) {
				continue
			}
			// Conservatively skip if any rule-evaluable field mutated since snapshot read
			// (e.g. AssignSessionSpeaker marking [我] updates self_participated without touching updated_at).
			if guard.HasSnapshot {
				curSelfPart := selfPartInt != 0
				curSelfTalkMs := extractSelfTalkMs(statsJSON, selfSpeakerMs)
				if kind != guard.Kind ||
					sourceType != guard.SourceType ||
					curSelfPart != guard.SelfParticipated ||
					startedAt != guard.StartedAt ||
					endedAt != guard.EndedAt ||
					durationMs != guard.DurationMs ||
					curSelfTalkMs != guard.SelfTalkMs ||
					tagsJSON != guard.TagsJSON {
					continue
				}
			}
			verifiedIDs = append(verifiedIDs, sid)
		}
		if len(verifiedIDs) == 0 {
			return nil
		}
		var pruneErr error
		out, pruneErr = pruneSessionIDsAudioWithUnlinkTx(ctx, tx, verifiedIDs, nowStr, unlinkFn)
		return pruneErr
	})
	if err != nil {
		return PruneDBResult{}, err
	}
	return out, nil
}
