package db

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"
)

const (
	RuntimeSettingsKeyPipeline         = "pipeline"
	RuntimeSettingsKeyLocalInferPaused = "local_infer_paused"
)

type RuntimeLocalInferPauseState struct {
	Paused   bool   `json:"paused"`
	PausedAt string `json:"paused_at,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

func (s *Store) GetRuntimeLocalInferPauseState(ctx context.Context) (RuntimeLocalInferPauseState, bool, error) {
	var rawJSON string
	err := s.reader.QueryRowContext(ctx, `
		SELECT value_json
		FROM runtime_settings
		WHERE key = ?
	`, RuntimeSettingsKeyLocalInferPaused).Scan(&rawJSON)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RuntimeLocalInferPauseState{}, false, nil
		}
		return RuntimeLocalInferPauseState{}, false, fmt.Errorf("load runtime local_infer_paused settings: %w", err)
	}
	var out RuntimeLocalInferPauseState
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &out); err != nil {
			return RuntimeLocalInferPauseState{}, false, fmt.Errorf("decode runtime local_infer_paused settings: %w", err)
		}
	}
	if !out.Paused {
		out.PausedAt = ""
		out.Reason = ""
	}
	return out, true, nil
}

func (s *Store) SaveRuntimeLocalInferPauseState(ctx context.Context, state RuntimeLocalInferPauseState, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !state.Paused {
		state.PausedAt = ""
		state.Reason = ""
	} else {
		state.PausedAt = strings.TrimSpace(state.PausedAt)
		state.Reason = strings.TrimSpace(state.Reason)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode runtime local_infer_paused settings: %w", err)
	}
	nowStr := FormatTimestamp(now.UTC())
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO runtime_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`, RuntimeSettingsKeyLocalInferPaused, string(raw), nowStr)
		return err
	}); err != nil {
		return fmt.Errorf("save runtime local_infer_paused settings: %w", err)
	}
	return nil
}

type RuntimeSeedASRSettings struct {
	APIKey     string `json:"api_key,omitempty"`
	ResourceID string `json:"resource_id,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
}

type RuntimeLocalInferSettings struct {
	URL    string `json:"url,omitempty"`
	APIKey string `json:"api_key,omitempty"`
}

type RuntimeLLMSettings struct {
	Provider        string `json:"provider,omitempty"`
	BaseURL         string `json:"base_url,omitempty"`
	APIKey          string `json:"api_key,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type RuntimeCorrectionSettings struct {
	Enabled         *bool  `json:"enabled,omitempty"`
	AudioGrounded   *bool  `json:"audio_grounded,omitempty"`
	AudioMode       string `json:"audio_mode,omitempty"`
	Provider        string `json:"provider,omitempty"`
	BaseURL         string `json:"base_url,omitempty"`
	APIKey          string `json:"api_key,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// RuntimePipelineSettings persists ONLY the core 3-tier transcription and
// correction overrides managed via the Web UI / settings API.
type RuntimePipelineSettings struct {
	ASRMode     string                    `json:"asr_mode,omitempty"`
	SeedASR     RuntimeSeedASRSettings    `json:"seed_asr"`
	LocalInfer  RuntimeLocalInferSettings `json:"local_infer"`
	LLM         RuntimeLLMSettings        `json:"llm"`
	Correction  RuntimeCorrectionSettings `json:"correction"`
	ExplicitSet map[string]bool           `json:"explicit_set,omitempty"`
}

func (r RuntimePipelineSettings) Clone() RuntimePipelineSettings {
	cp := r
	if r.Correction.Enabled != nil {
		cp.Correction.Enabled = new(*r.Correction.Enabled)
	}
	if r.Correction.AudioGrounded != nil {
		cp.Correction.AudioGrounded = new(*r.Correction.AudioGrounded)
	}
	if r.ExplicitSet != nil {
		cp.ExplicitSet = maps.Clone(r.ExplicitSet)
	}
	return cp
}

func (r RuntimePipelineSettings) HasExplicit(field string) bool {
	return r.ExplicitSet != nil && r.ExplicitSet[field]
}

// GetRuntimePipelineSettings loads the persisted pipeline runtime settings row.
// Returns (zero, "", false, nil) if no row has been saved yet.
func (s *Store) GetRuntimePipelineSettings(ctx context.Context) (RuntimePipelineSettings, string, bool, error) {
	var (
		rawJSON   string
		updatedAt string
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT value_json, updated_at
		FROM runtime_settings
		WHERE key = ?
	`, RuntimeSettingsKeyPipeline).Scan(&rawJSON, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RuntimePipelineSettings{}, "", false, nil
		}
		return RuntimePipelineSettings{}, "", false, fmt.Errorf("load runtime pipeline settings: %w", err)
	}
	var out RuntimePipelineSettings
	if strings.TrimSpace(rawJSON) != "" {
		if err := json.Unmarshal([]byte(rawJSON), &out); err != nil {
			return RuntimePipelineSettings{}, "", false, fmt.Errorf("decode runtime pipeline settings: %w", err)
		}
	}
	return out, updatedAt, true, nil
}

// SaveRuntimePipelineSettings atomically persists the pipeline runtime settings JSON row.
func (s *Store) SaveRuntimePipelineSettings(ctx context.Context, settings RuntimePipelineSettings, now time.Time) (string, error) {
	raw, err := json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("encode runtime pipeline settings: %w", err)
	}
	nowStr := FormatTimestamp(now.UTC())
	if err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO runtime_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET
				value_json = excluded.value_json,
				updated_at = excluded.updated_at
		`, RuntimeSettingsKeyPipeline, string(raw), nowStr)
		return err
	}); err != nil {
		return "", fmt.Errorf("save runtime pipeline settings: %w", err)
	}
	return nowStr, nil
}
