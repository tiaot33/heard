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

const RuntimeSettingsKeyPipeline = "pipeline"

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
	BaseURL         string `json:"base_url,omitempty"`
	APIKey          string `json:"api_key,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type RuntimeCorrectionSettings struct {
	Enabled         *bool  `json:"enabled,omitempty"`
	AudioGrounded   *bool  `json:"audio_grounded,omitempty"`
	AudioMode       string `json:"audio_mode,omitempty"`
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
