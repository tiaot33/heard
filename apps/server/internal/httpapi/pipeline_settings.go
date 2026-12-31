package httpapi

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	maxPipelineSettingsBodyBytes = 64 << 10
)

// PipelineApplyHook validates and builds new runtime providers for nextCfg without
// mutating live worker state yet. The returned commit closure is called only after
// SQLite persistence succeeds so DB and in-memory worker state never diverge.
type PipelineApplyHook func(nextCfg config.Config) (commit func(), err error)

type PipelineSettingsManagerConfig struct {
	Store             *db.Store
	BaseConfig        config.Config
	LocalInferMonitor *provider.LocalInferMonitor
	LocalInferOps     *LocalInferOpsManager
	ApplyHook         PipelineApplyHook
	HTTPClient        *http.Client
	Now               func() time.Time
}

type PipelineSettingsManager struct {
	store             *db.Store
	baseCfg           config.Config
	localInferMonitor *provider.LocalInferMonitor
	localInferOps     *LocalInferOpsManager
	applyHook         PipelineApplyHook
	httpClient        *http.Client
	now               func() time.Time

	mu        sync.RWMutex
	saved     db.RuntimePipelineSettings
	updatedAt string
	effective config.Config
}

func NewPipelineSettingsManager(cfg PipelineSettingsManagerConfig) (*PipelineSettingsManager, error) {
	if cfg.Store == nil {
		return nil, errors.New("pipeline settings store is required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	m := &PipelineSettingsManager{
		store:             cfg.Store,
		baseCfg:           cfg.BaseConfig,
		localInferMonitor: cfg.LocalInferMonitor,
		localInferOps:     cfg.LocalInferOps,
		applyHook:         cfg.ApplyHook,
		httpClient:        cfg.HTTPClient,
		now:               nowFn,
	}
	m.effective = mergePipelineConfig(m.baseCfg, m.saved)
	return m, nil
}

// SetApplyHook sets or replaces the two-phase hot-swap hook after worker construction.
func (m *PipelineSettingsManager) SetApplyHook(fn PipelineApplyHook) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.applyHook = fn
	m.mu.Unlock()
}

// SetLocalInferMonitor attaches the live local-infer monitor after initialization.
func (m *PipelineSettingsManager) SetLocalInferMonitor(mon *provider.LocalInferMonitor) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.localInferMonitor = mon
	m.mu.Unlock()
}

// SetLocalInferOps attaches the live local-infer pause/unload manager after initialization.
func (m *PipelineSettingsManager) SetLocalInferOps(ops *LocalInferOpsManager) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.localInferOps = ops
	m.mu.Unlock()
}

// LoadInitial loads any persisted runtime_settings row from SQLite and returns the
// merged cold-start effective config (enforcing env_locked > db > yaml > default).
func (m *PipelineSettingsManager) LoadInitial(ctx context.Context) (config.Config, error) {
	saved, updatedAt, ok, err := m.store.GetRuntimePipelineSettings(ctx)
	if err != nil {
		return config.Config{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ok {
		m.saved = saved
		m.updatedAt = updatedAt
	} else {
		m.saved = db.RuntimePipelineSettings{}
		m.updatedAt = ""
	}
	m.effective = mergePipelineConfig(m.baseCfg, m.saved)
	return m.effective, nil
}

// EffectiveConfig returns a snapshot of the currently active merged config.
func (m *PipelineSettingsManager) EffectiveConfig() config.Config {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.effective
}

// MaskSecret returns a safe display mask exposing at most the last 4 runes for
// sufficiently long secrets and never echoing short keys in full.
func MaskSecret(secret string) string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	n := len(runes)
	if n <= 4 {
		return "••••"
	}
	if n <= 8 {
		return "••••" + string(runes[n-2:])
	}
	return "••••" + string(runes[n-4:])
}

type SeedASRSettingsView struct {
	APIKeyConfigured bool   `json:"api_key_configured"`
	APIKeyMasked     string `json:"api_key_masked"`
	APIKeySource     string `json:"api_key_source"`
	ResourceID       string `json:"resource_id"`
	ResourceIDSource string `json:"resource_id_source"`
	BaseURL          string `json:"base_url"`
	BaseURLSource    string `json:"base_url_source"`
}

type LocalInferSettingsView struct {
	URL              string                `json:"url"`
	URLSource        string                `json:"url_source"`
	APIKeyConfigured bool                  `json:"api_key_configured"`
	APIKeyMasked     string                `json:"api_key_masked"`
	APIKeySource     string                `json:"api_key_source"`
	Node             *LocalInferNodeStatus `json:"node,omitempty"`
}

type LLMSettingsView struct {
	Provider              string `json:"provider"`
	ProviderSource        string `json:"provider_source"`
	BaseURL               string `json:"base_url"`
	BaseURLSource         string `json:"base_url_source"`
	APIKeyConfigured      bool   `json:"api_key_configured"`
	APIKeyMasked          string `json:"api_key_masked"`
	APIKeySource          string `json:"api_key_source"`
	Model                 string `json:"model"`
	ModelSource           string `json:"model_source"`
	ReasoningEffort       string `json:"reasoning_effort"`
	ReasoningEffortSource string `json:"reasoning_effort_source"`
}

type CorrectionSettingsView struct {
	Enabled                   bool   `json:"enabled"`
	EnabledSource             string `json:"enabled_source"`
	AudioGrounded             bool   `json:"audio_grounded"`
	AudioGroundedSource       string `json:"audio_grounded_source"`
	AudioMode                 string `json:"audio_mode"`
	AudioModeSource           string `json:"audio_mode_source"`
	Provider                  string `json:"provider"`
	ProviderEffective         string `json:"provider_effective"`
	ProviderSource            string `json:"provider_source"`
	BaseURL                   string `json:"base_url"`
	BaseURLEffective          string `json:"base_url_effective"`
	BaseURLSource             string `json:"base_url_source"`
	APIKeyConfigured          bool   `json:"api_key_configured"`
	APIKeyEffectiveConfigured bool   `json:"api_key_effective_configured"`
	APIKeyMasked              string `json:"api_key_masked"`
	APIKeySource              string `json:"api_key_source"`
	Model                     string `json:"model"`
	ModelEffective            string `json:"model_effective"`
	ModelSource               string `json:"model_source"`
	ReasoningEffort           string `json:"reasoning_effort"`
	ReasoningEffortEffective  string `json:"reasoning_effort_effective"`
	ReasoningEffortSource     string `json:"reasoning_effort_source"`
}

type PipelineReadiness struct {
	ASRConfigured      bool   `json:"asr_configured"`
	ASRBackend         string `json:"asr_backend"`
	SeedASRReady       bool   `json:"seed_asr_ready"`
	LocalInferReady    bool   `json:"local_infer_ready"`
	LLMReady           bool   `json:"llm_ready"`
	CorrectionReady    bool   `json:"correction_ready"`
	AudioGroundedReady bool   `json:"audio_grounded_ready"`
}

type PipelineSettingsResponse struct {
	ASRMode       string                 `json:"asr_mode"`
	ASRModeSource string                 `json:"asr_mode_source"`
	SeedASR       SeedASRSettingsView    `json:"seed_asr"`
	LocalInfer    LocalInferSettingsView `json:"local_infer"`
	LLM           LLMSettingsView        `json:"llm"`
	Correction    CorrectionSettingsView `json:"correction"`
	Readiness     PipelineReadiness      `json:"readiness"`
	UpdatedAt     string                 `json:"updated_at,omitempty"`
}

type SeedASRSettingsUpdate struct {
	APIKey     *string `json:"api_key,omitempty"`
	ResourceID *string `json:"resource_id,omitempty"`
	BaseURL    *string `json:"base_url,omitempty"`
}

type LocalInferSettingsUpdate struct {
	URL    *string `json:"url,omitempty"`
	APIKey *string `json:"api_key,omitempty"`
}

type LLMSettingsUpdate struct {
	Provider        *string `json:"provider,omitempty"`
	BaseURL         *string `json:"base_url,omitempty"`
	APIKey          *string `json:"api_key,omitempty"`
	Model           *string `json:"model,omitempty"`
	ReasoningEffort *string `json:"reasoning_effort,omitempty"`
}

type CorrectionSettingsUpdate struct {
	Enabled         *bool   `json:"enabled,omitempty"`
	AudioGrounded   *bool   `json:"audio_grounded,omitempty"`
	AudioMode       *string `json:"audio_mode,omitempty"`
	Provider        *string `json:"provider,omitempty"`
	BaseURL         *string `json:"base_url,omitempty"`
	APIKey          *string `json:"api_key,omitempty"`
	Model           *string `json:"model,omitempty"`
	ReasoningEffort *string `json:"reasoning_effort,omitempty"`
}

type PipelineSettingsUpdateRequest struct {
	ASRMode    *string                   `json:"asr_mode,omitempty"`
	SeedASR    *SeedASRSettingsUpdate    `json:"seed_asr,omitempty"`
	LocalInfer *LocalInferSettingsUpdate `json:"local_infer,omitempty"`
	LLM        *LLMSettingsUpdate        `json:"llm,omitempty"`
	Correction *CorrectionSettingsUpdate `json:"correction,omitempty"`
}

type PipelineTestRequest struct {
	Target     string                    `json:"target"`
	SeedASR    *SeedASRSettingsUpdate    `json:"seed_asr,omitempty"`
	LocalInfer *LocalInferSettingsUpdate `json:"local_infer,omitempty"`
	LLM        *LLMSettingsUpdate        `json:"llm,omitempty"`
	Correction *CorrectionSettingsUpdate `json:"correction,omitempty"`
}

type PipelineTestResponse struct {
	OK        bool           `json:"ok"`
	Target    string         `json:"target"`
	LatencyMs int64          `json:"latency_ms"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details,omitempty"`
}

func resolveFieldSource(base config.Config, saved db.RuntimePipelineSettings, eff config.Config, key string) string {
	if base.IsFieldLocked(key) {
		return "env_locked"
	}
	if saved.HasExplicit(key) && !isRedundantDBOverride(base, saved, eff, key) {
		return "db"
	}
	return base.FieldSource(key)
}

// isRedundantDBOverride reports whether a persisted DB override matches the
// cold-start base/default value without changing behavior, so previously saved
// untouched empty/default fields never display misleading "Web 已保存" badges.
func isRedundantDBOverride(base config.Config, saved db.RuntimePipelineSettings, eff config.Config, key string) bool {
	if base.FieldSource(key) != "default" {
		return false
	}
	switch key {
	case "seed_asr.resource_id":
		return cmp.Or(strings.TrimSpace(saved.SeedASR.ResourceID), config.DefaultSeedASRResourceID) == base.EffectiveSeedASRResourceID()
	case "seed_asr.base_url":
		return cmp.Or(strings.TrimRight(strings.TrimSpace(saved.SeedASR.BaseURL), "/"), config.DefaultSeedASRBaseURL) == strings.TrimRight(base.EffectiveSeedASRBaseURL(), "/")
	case "local_infer.url":
		return strings.TrimSpace(saved.LocalInfer.URL) == base.NormalizedLocalInferURL()
	case "llm.provider":
		return config.NormalizeCloudProvider(saved.LLM.Provider) == base.EffectiveLLMProvider()
	case "llm.base_url":
		return strings.TrimSpace(saved.LLM.BaseURL) == strings.TrimSpace(base.LLMBaseURL)
	case "llm.model":
		return strings.TrimSpace(saved.LLM.Model) == strings.TrimSpace(base.LLMModel)
	case "llm.reasoning_effort":
		return strings.ToLower(strings.TrimSpace(saved.LLM.ReasoningEffort)) == strings.ToLower(strings.TrimSpace(base.LLMReasoningEffort))
	case "correction.enabled":
		if saved.Correction.Enabled == nil {
			return true
		}
		// When base did not configure correction.enabled, implicit default is true iff LLM or explicit correction fields exist.
		implicit := eff.LLMEnabled() ||
			strings.TrimSpace(eff.RawCorrectionBaseURL) != "" ||
			strings.TrimSpace(eff.RawCorrectionAPIKey) != "" ||
			strings.TrimSpace(eff.RawCorrectionModel) != ""
		return *saved.Correction.Enabled == implicit
	case "correction.audio_grounded":
		return saved.Correction.AudioGrounded == nil || *saved.Correction.AudioGrounded == base.CorrectionAudioGrounded
	case "correction.audio_mode":
		mode := cmp.Or(strings.ToLower(strings.TrimSpace(saved.Correction.AudioMode)), config.DefaultCorrectionAudioMode)
		return mode == base.EffectiveCorrectionAudioMode()
	case "correction.provider":
		return strings.ToLower(strings.TrimSpace(saved.Correction.Provider)) == strings.ToLower(strings.TrimSpace(base.RawCorrectionProvider))
	case "correction.base_url":
		return strings.TrimSpace(saved.Correction.BaseURL) == strings.TrimSpace(base.RawCorrectionBaseURL)
	case "correction.model":
		return strings.TrimSpace(saved.Correction.Model) == strings.TrimSpace(base.RawCorrectionModel)
	case "correction.reasoning_effort":
		return strings.ToLower(strings.TrimSpace(saved.Correction.ReasoningEffort)) == strings.ToLower(strings.TrimSpace(base.CorrectionReasoningEffort))
	default:
		return false
	}
}

func mergePipelineConfig(base config.Config, saved db.RuntimePipelineSettings) config.Config {
	eff := base

	if !base.IsFieldLocked("asr_mode") && saved.HasExplicit("asr_mode") {
		eff.ASRProvider = strings.ToLower(strings.TrimSpace(saved.ASRMode))
	}
	if !base.IsFieldLocked("seed_asr.api_key") && saved.HasExplicit("seed_asr.api_key") && strings.TrimSpace(saved.SeedASR.APIKey) != "" {
		eff.ASRSeedAPIKey = strings.TrimSpace(saved.SeedASR.APIKey)
	}
	if !base.IsFieldLocked("seed_asr.resource_id") && saved.HasExplicit("seed_asr.resource_id") {
		eff.ASRSeedResourceID = strings.TrimSpace(saved.SeedASR.ResourceID)
	}
	if !base.IsFieldLocked("seed_asr.base_url") && saved.HasExplicit("seed_asr.base_url") {
		eff.ASRSeedBaseURL = strings.TrimSpace(saved.SeedASR.BaseURL)
	}

	if !base.IsFieldLocked("local_infer.url") && saved.HasExplicit("local_infer.url") {
		eff.LocalInferURL = strings.TrimSpace(saved.LocalInfer.URL)
	}
	if !base.IsFieldLocked("local_infer.api_key") && saved.HasExplicit("local_infer.api_key") && strings.TrimSpace(saved.LocalInfer.APIKey) != "" {
		eff.LocalInferAPIKey = strings.TrimSpace(saved.LocalInfer.APIKey)
	}

	if !base.IsFieldLocked("llm.provider") && saved.HasExplicit("llm.provider") {
		eff.LLMProvider = strings.ToLower(strings.TrimSpace(saved.LLM.Provider))
	}
	if !base.IsFieldLocked("llm.base_url") && saved.HasExplicit("llm.base_url") {
		eff.LLMBaseURL = strings.TrimSpace(saved.LLM.BaseURL)
	}
	if !base.IsFieldLocked("llm.api_key") && saved.HasExplicit("llm.api_key") && strings.TrimSpace(saved.LLM.APIKey) != "" {
		eff.LLMAPIKey = strings.TrimSpace(saved.LLM.APIKey)
	}
	if !base.IsFieldLocked("llm.model") && saved.HasExplicit("llm.model") {
		eff.LLMModel = strings.TrimSpace(saved.LLM.Model)
	}
	if !base.IsFieldLocked("llm.reasoning_effort") && saved.HasExplicit("llm.reasoning_effort") {
		eff.LLMReasoningEffort = strings.ToLower(strings.TrimSpace(saved.LLM.ReasoningEffort))
	}

	if !base.IsFieldLocked("correction.enabled") && saved.HasExplicit("correction.enabled") && saved.Correction.Enabled != nil {
		eff.CorrectionEnabled = new(*saved.Correction.Enabled)
	}
	if !base.IsFieldLocked("correction.audio_grounded") && saved.HasExplicit("correction.audio_grounded") && saved.Correction.AudioGrounded != nil {
		eff.CorrectionAudioGrounded = *saved.Correction.AudioGrounded
	}
	if !base.IsFieldLocked("correction.audio_mode") && saved.HasExplicit("correction.audio_mode") {
		mode := strings.ToLower(strings.TrimSpace(saved.Correction.AudioMode))
		if mode == "" {
			mode = config.DefaultCorrectionAudioMode
		}
		eff.CorrectionAudioMode = mode
	}

	rawCorrProvider := strings.ToLower(strings.TrimSpace(base.RawCorrectionProvider))
	rawCorrBase := strings.TrimSpace(base.RawCorrectionBaseURL)
	rawCorrKey := strings.TrimSpace(base.RawCorrectionAPIKey)
	rawCorrModel := strings.TrimSpace(base.RawCorrectionModel)
	if !base.IsFieldLocked("correction.provider") && saved.HasExplicit("correction.provider") {
		rawCorrProvider = strings.ToLower(strings.TrimSpace(saved.Correction.Provider))
	}
	if !base.IsFieldLocked("correction.base_url") && saved.HasExplicit("correction.base_url") {
		rawCorrBase = strings.TrimSpace(saved.Correction.BaseURL)
	}
	if !base.IsFieldLocked("correction.api_key") && saved.HasExplicit("correction.api_key") && strings.TrimSpace(saved.Correction.APIKey) != "" {
		rawCorrKey = strings.TrimSpace(saved.Correction.APIKey)
	}
	if !base.IsFieldLocked("correction.model") && saved.HasExplicit("correction.model") {
		rawCorrModel = strings.TrimSpace(saved.Correction.Model)
	}
	if !base.IsFieldLocked("correction.reasoning_effort") && saved.HasExplicit("correction.reasoning_effort") {
		eff.CorrectionReasoningEffort = strings.ToLower(strings.TrimSpace(saved.Correction.ReasoningEffort))
	}

	eff.RawCorrectionProvider = rawCorrProvider
	eff.RawCorrectionBaseURL = rawCorrBase
	eff.RawCorrectionAPIKey = rawCorrKey
	eff.RawCorrectionModel = rawCorrModel
	eff.CorrectionProvider = rawCorrProvider
	eff.CorrectionBaseURL = rawCorrBase
	eff.CorrectionAPIKey = rawCorrKey
	eff.CorrectionModel = rawCorrModel

	// Recompute inherited correction fields to match config.normalizeConfig semantics.
	effCorrKey := eff.EffectiveCorrectionAPIKey()
	eff.CorrectionBaseURL = eff.EffectiveCorrectionBaseURL()
	eff.CorrectionAPIKey = effCorrKey
	eff.CorrectionModel = eff.EffectiveCorrectionModel()

	// Recompute inherited embedding fields from raw overrides so rotating LLM
	// provider/URL/Key in SQLite runtime_settings propagates safely.
	rawEmbProvider := strings.ToLower(strings.TrimSpace(base.RawEmbeddingProvider))
	rawEmbBase := strings.TrimSpace(base.RawEmbeddingBaseURL)
	rawEmbKey := strings.TrimSpace(base.RawEmbeddingAPIKey)
	eff.RawEmbeddingProvider = rawEmbProvider
	eff.RawEmbeddingBaseURL = rawEmbBase
	eff.RawEmbeddingAPIKey = rawEmbKey
	eff.EmbeddingProvider = rawEmbProvider
	eff.EmbeddingBaseURL = rawEmbBase
	eff.EmbeddingAPIKey = rawEmbKey
	if eff.EmbeddingEnabled() {
		effEmbKey := eff.EffectiveEmbeddingAPIKey()
		eff.EmbeddingBaseURL = eff.EffectiveEmbeddingBaseURL()
		eff.EmbeddingAPIKey = effEmbKey
	}

	return eff
}

// LocalInferNodeStatusFromStatus converts a provider.LocalInferStatus snapshot into
// the HTTP DTO shared by /api/v1/capabilities, /api/v1/ops/status, and /api/v1/settings/pipeline.
func LocalInferNodeStatusFromStatus(li provider.LocalInferStatus) *LocalInferNodeStatus {
	var checkedAt string
	if !li.LastCheckedAt.IsZero() {
		checkedAt = li.LastCheckedAt.UTC().Format(time.RFC3339)
	}
	var rt *LocalInferRuntimeStatus
	if li.Runtime != nil {
		rt = &LocalInferRuntimeStatus{
			Backend:          li.Runtime.Backend,
			Threads:          li.Runtime.Threads,
			Preload:          li.Runtime.Preload,
			IdleUnloadSec:    li.Runtime.IdleUnloadSec,
			MaxUploadBytes:   li.Runtime.MaxUploadBytes,
			UploadTimeoutSec: li.Runtime.UploadTimeoutSec,
			AutoDownload:     li.Runtime.AutoDownload,
		}
	}
	return &LocalInferNodeStatus{
		Configured:      li.Configured,
		Discovered:      li.Discovered,
		Active:          li.Active,
		Online:          li.Online,
		URL:             li.URL,
		Device:          li.Device,
		ASRBackend:      li.ASRBackend,
		DiarizerBackend: li.DiarizerBackend,
		AlignerBackend:  li.AlignerBackend,
		ModelsLoaded:    li.ModelsLoaded,
		ActiveJobs:      li.ActiveJobs,
		QueuedJobs:      li.QueuedJobs,
		MaxQueueSize:    li.MaxQueueSize,
		QueueDepth:      li.QueueDepth,
		Runtime:         rt,
		LastCheckedAt:   checkedAt,
		LastError:       li.LastError,
	}
}

func (m *PipelineSettingsManager) Snapshot() PipelineSettingsResponse {
	m.mu.RLock()
	base := m.baseCfg
	saved := m.saved.Clone()
	eff := m.effective
	updatedAt := m.updatedAt
	mon := m.localInferMonitor
	ops := m.localInferOps
	m.mu.RUnlock()

	var nodeStatus *LocalInferNodeStatus
	var liOnline, liActive bool
	if mon != nil {
		li := mon.Status()
		liOnline = li.Online
		liActive = li.Active
		nodeStatus = LocalInferNodeStatusFromStatus(li)
	}
	if ops != nil {
		pst := ops.PauseState()
		if nodeStatus != nil {
			ApplyLocalInferPauseState(nodeStatus, pst)
		} else if pst.Paused {
			nodeStatus = &LocalInferNodeStatus{
				Paused:      true,
				PausedAt:    pst.PausedAt,
				PauseReason: pst.Reason,
			}
		}
	}

	effASR := eff.EffectiveASRProvider()
	asrMode := effASR
	if asrMode == "" {
		if liActive {
			asrMode = "local_infer"
		} else {
			asrMode = "disabled"
		}
	}
	asrBackend := effASR
	if asrBackend == "" && liActive {
		asrBackend = "local_infer"
	}
	asrConfigured := asrBackend != "" && asrBackend != "disabled"

	seedKey := eff.EffectiveSeedASRAPIKey()
	liURL := cmp.Or(eff.NormalizedLocalInferURL(), config.DefaultLocalInferLoopbackURL)
	liKey := strings.TrimSpace(eff.LocalInferAPIKey)
	llmProv := eff.EffectiveLLMProvider()
	llmKey := strings.TrimSpace(eff.LLMAPIKey)
	corrProv := eff.EffectiveCorrectionProvider()
	corrRawKey := strings.TrimSpace(eff.RawCorrectionAPIKey)
	corrEffKey := strings.TrimSpace(eff.CorrectionAPIKey)
	corrEffBase := strings.TrimSpace(eff.CorrectionBaseURL)
	corrEffModel := strings.TrimSpace(eff.CorrectionModel)

	llmReady := (!providerNeedsBaseURL(llmProv) || strings.TrimSpace(eff.LLMBaseURL) != "") && llmKey != "" && strings.TrimSpace(eff.LLMModel) != ""
	corrReady := eff.CorrectionActive() && (!providerNeedsBaseURL(corrProv) || corrEffBase != "") && corrEffKey != "" && corrEffModel != ""

	return PipelineSettingsResponse{
		ASRMode:       asrMode,
		ASRModeSource: resolveFieldSource(base, saved, eff, "asr_mode"),
		SeedASR: SeedASRSettingsView{
			APIKeyConfigured: seedKey != "",
			APIKeyMasked:     MaskSecret(seedKey),
			APIKeySource:     resolveFieldSource(base, saved, eff, "seed_asr.api_key"),
			ResourceID:       eff.EffectiveSeedASRResourceID(),
			ResourceIDSource: resolveFieldSource(base, saved, eff, "seed_asr.resource_id"),
			BaseURL:          eff.EffectiveSeedASRBaseURL(),
			BaseURLSource:    resolveFieldSource(base, saved, eff, "seed_asr.base_url"),
		},
		LocalInfer: LocalInferSettingsView{
			URL:              liURL,
			URLSource:        resolveFieldSource(base, saved, eff, "local_infer.url"),
			APIKeyConfigured: liKey != "",
			APIKeyMasked:     MaskSecret(liKey),
			APIKeySource:     resolveFieldSource(base, saved, eff, "local_infer.api_key"),
			Node:             nodeStatus,
		},
		LLM: LLMSettingsView{
			Provider:              llmProv,
			ProviderSource:        resolveFieldSource(base, saved, eff, "llm.provider"),
			BaseURL:               strings.TrimSpace(eff.LLMBaseURL),
			BaseURLSource:         resolveFieldSource(base, saved, eff, "llm.base_url"),
			APIKeyConfigured:      llmKey != "",
			APIKeyMasked:          MaskSecret(llmKey),
			APIKeySource:          resolveFieldSource(base, saved, eff, "llm.api_key"),
			Model:                 strings.TrimSpace(eff.LLMModel),
			ModelSource:           resolveFieldSource(base, saved, eff, "llm.model"),
			ReasoningEffort:       strings.TrimSpace(eff.LLMReasoningEffort),
			ReasoningEffortSource: resolveFieldSource(base, saved, eff, "llm.reasoning_effort"),
		},
		Correction: CorrectionSettingsView{
			Enabled:                   eff.CorrectionActive(),
			EnabledSource:             resolveFieldSource(base, saved, eff, "correction.enabled"),
			AudioGrounded:             eff.CorrectionAudioGrounded,
			AudioGroundedSource:       resolveFieldSource(base, saved, eff, "correction.audio_grounded"),
			AudioMode:                 eff.EffectiveCorrectionAudioMode(),
			AudioModeSource:           resolveFieldSource(base, saved, eff, "correction.audio_mode"),
			Provider:                  strings.TrimSpace(eff.RawCorrectionProvider),
			ProviderEffective:         corrProv,
			ProviderSource:            resolveFieldSource(base, saved, eff, "correction.provider"),
			BaseURL:                   strings.TrimSpace(eff.RawCorrectionBaseURL),
			BaseURLEffective:          corrEffBase,
			BaseURLSource:             resolveFieldSource(base, saved, eff, "correction.base_url"),
			APIKeyConfigured:          corrRawKey != "",
			APIKeyEffectiveConfigured: corrEffKey != "",
			APIKeyMasked:              MaskSecret(corrRawKey),
			APIKeySource:              resolveFieldSource(base, saved, eff, "correction.api_key"),
			Model:                     strings.TrimSpace(eff.RawCorrectionModel),
			ModelEffective:            corrEffModel,
			ModelSource:               resolveFieldSource(base, saved, eff, "correction.model"),
			ReasoningEffort:           strings.TrimSpace(eff.CorrectionReasoningEffort),
			ReasoningEffortEffective:  eff.EffectiveCorrectionReasoningEffort(),
			ReasoningEffortSource:     resolveFieldSource(base, saved, eff, "correction.reasoning_effort"),
		},
		Readiness: PipelineReadiness{
			ASRConfigured:      asrConfigured,
			ASRBackend:         asrBackend,
			SeedASRReady:       seedKey != "",
			LocalInferReady:    liOnline,
			LLMReady:           llmReady,
			CorrectionReady:    corrReady,
			AudioGroundedReady: corrReady && eff.CorrectionAudioGrounded,
		},
		UpdatedAt: updatedAt,
	}
}

func normalizeSubmittedLocalInferURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	return config.NormalizeLocalInferRootURL(trimmed)
}

func providerNeedsBaseURL(providerName string) bool {
	return config.NormalizeCloudProvider(providerName) != config.CloudProviderGemini
}

func effectiveProviderOriginURL(providerName, baseURL string) string {
	return config.EffectiveProviderOriginURL(providerName, baseURL)
}

func sameProviderAndOrigin(provA, urlA, provB, urlB string) bool {
	normA := config.NormalizeCloudProvider(provA)
	normB := config.NormalizeCloudProvider(provB)
	if normA != normB {
		return false
	}
	return sameOriginURL(effectiveProviderOriginURL(normA, urlA), effectiveProviderOriginURL(normB, urlB))
}

func validateSettingsCloudProvider(label, raw string, allowEmpty bool) error {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		if allowEmpty {
			return nil
		}
		return fmt.Errorf("%s 不能为空（可选 openai_compat 或 gemini）", label)
	}
	switch p {
	case config.CloudProviderOpenAICompat, config.CloudProviderGemini:
		return nil
	default:
		return fmt.Errorf("%s 不支持的值 %q（可选 openai_compat 或 gemini）", label, raw)
	}
}

func sameOriginURL(aRaw, bRaw string) bool {
	ua, errA := url.Parse(strings.TrimSpace(aRaw))
	ub, errB := url.Parse(strings.TrimSpace(bRaw))
	if errA != nil || errB != nil {
		return false
	}
	if ua.User != nil || ub.User != nil {
		return false
	}
	schemeA := strings.ToLower(strings.TrimSpace(ua.Scheme))
	schemeB := strings.ToLower(strings.TrimSpace(ub.Scheme))
	if (schemeA != "http" && schemeA != "https") || schemeA != schemeB {
		return false
	}
	hostA := strings.ToLower(strings.TrimSpace(ua.Hostname()))
	hostB := strings.ToLower(strings.TrimSpace(ub.Hostname()))
	if hostA == "" || hostA != hostB {
		return false
	}
	effectivePort := func(u *url.URL, scheme string) string {
		if p := u.Port(); p != "" {
			return p
		}
		if scheme == "https" {
			return "443"
		}
		return "80"
	}
	return effectivePort(ua, schemeA) == effectivePort(ub, schemeB)
}

func noRedirectProbeClient(client *http.Client, timeout time.Duration) *http.Client {
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if client != nil {
		cloned := *client
		cloned.CheckRedirect = noRedirect
		return &cloned
	}
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: noRedirect,
	}
}

func validateSettingsHTTPURL(label, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s 必须是合法的 http(s) 地址", label)
	}
	if u.User != nil {
		return fmt.Errorf("%s 不能包含 URL 凭据信息", label)
	}
	if strings.TrimSpace(u.Hostname()) == "" || strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%s 缺少有效主机名", label)
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("%s 端口必须在 1–65535 之间", label)
		}
	}
	if u.Fragment != "" {
		return fmt.Errorf("%s 不能包含 URL 片段 (#)", label)
	}
	return nil
}

func validateSettingsReasoningEffort(label, raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "minimal", "low", "medium", "high", "xhigh", "max", "omit", "default":
		return nil
	default:
		return fmt.Errorf("%s 不支持的值 %q（可选 none/minimal/low/medium/high/xhigh/max/omit）", label, raw)
	}
}

type pipelineSettingsValidationError struct {
	msg string
}

func (e *pipelineSettingsValidationError) Error() string {
	return e.msg
}

func validationErr(format string, args ...any) error {
	return &pipelineSettingsValidationError{msg: fmt.Sprintf(format, args...)}
}

func (m *PipelineSettingsManager) Update(ctx context.Context, req PipelineSettingsUpdateRequest) (PipelineSettingsResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	base := m.baseCfg
	nextSaved := m.saved.Clone()
	if nextSaved.ExplicitSet == nil {
		nextSaved.ExplicitSet = make(map[string]bool)
	}
	curEff := m.effective

	checkLockedString := func(field, submitted, current string) error {
		if !base.IsFieldLocked(field) {
			return nil
		}
		if submitted != current {
			return validationErr("字段 %s 已被环境变量或启动参数锁定，无法在 Web 端修改", field)
		}
		return nil
	}
	checkLockedSecret := func(field, submitted string) error {
		if !base.IsFieldLocked(field) {
			return nil
		}
		if submitted != "" {
			return validationErr("字段 %s 已被环境变量或启动参数锁定，无法在 Web 端修改", field)
		}
		return nil
	}

	var pendingASRMode string
	if req.ASRMode != nil {
		mode := strings.ToLower(strings.TrimSpace(*req.ASRMode))
		if mode != "" {
			switch mode {
			case "seed_asr", "local_infer", "disabled":
			default:
				return PipelineSettingsResponse{}, validationErr("asr_mode 必须是 seed_asr、local_infer 或 disabled")
			}
			curMode := curEff.EffectiveASRProvider()
			if err := checkLockedString("asr_mode", mode, curMode); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("asr_mode") {
				pendingASRMode = mode
			}
		}
	}

	if req.SeedASR != nil {
		if req.SeedASR.APIKey != nil {
			key := strings.TrimSpace(*req.SeedASR.APIKey)
			if err := checkLockedSecret("seed_asr.api_key", key); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if key != "" && !base.IsFieldLocked("seed_asr.api_key") {
				nextSaved.SeedASR.APIKey = key
				nextSaved.ExplicitSet["seed_asr.api_key"] = true
			}
		}
		if req.SeedASR.ResourceID != nil {
			rid := strings.TrimSpace(*req.SeedASR.ResourceID)
			curRID := curEff.EffectiveSeedASRResourceID()
			effectiveSubmitted := cmp.Or(rid, config.DefaultSeedASRResourceID)
			if err := checkLockedString("seed_asr.resource_id", effectiveSubmitted, curRID); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("seed_asr.resource_id") {
				if effectiveSubmitted == base.EffectiveSeedASRResourceID() {
					nextSaved.SeedASR.ResourceID = ""
					delete(nextSaved.ExplicitSet, "seed_asr.resource_id")
				} else {
					if rid == config.DefaultSeedASRResourceID {
						rid = ""
					}
					nextSaved.SeedASR.ResourceID = rid
					nextSaved.ExplicitSet["seed_asr.resource_id"] = true
				}
			}
		}
		if req.SeedASR.BaseURL != nil {
			u := strings.TrimRight(strings.TrimSpace(*req.SeedASR.BaseURL), "/")
			if err := validateSettingsHTTPURL("seed_asr.base_url", u); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			curURL := strings.TrimRight(curEff.EffectiveSeedASRBaseURL(), "/")
			effectiveSubmitted := cmp.Or(u, config.DefaultSeedASRBaseURL)
			if err := checkLockedString("seed_asr.base_url", effectiveSubmitted, curURL); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("seed_asr.base_url") {
				if effectiveSubmitted == strings.TrimRight(base.EffectiveSeedASRBaseURL(), "/") {
					nextSaved.SeedASR.BaseURL = ""
					delete(nextSaved.ExplicitSet, "seed_asr.base_url")
				} else {
					if u == config.DefaultSeedASRBaseURL {
						u = ""
					}
					nextSaved.SeedASR.BaseURL = u
					nextSaved.ExplicitSet["seed_asr.base_url"] = true
				}
			}
		}
	}

	if req.LocalInfer != nil {
		if req.LocalInfer.URL != nil {
			u := normalizeSubmittedLocalInferURL(*req.LocalInfer.URL)
			if err := validateSettingsHTTPURL("local_infer.url", u); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			curURL := cmp.Or(curEff.NormalizedLocalInferURL(), config.DefaultLocalInferLoopbackURL)
			effectiveSubmitted := cmp.Or(u, config.DefaultLocalInferLoopbackURL)
			if err := checkLockedString("local_infer.url", effectiveSubmitted, curURL); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("local_infer.url") {
				if u == base.NormalizedLocalInferURL() {
					nextSaved.LocalInfer.URL = ""
					delete(nextSaved.ExplicitSet, "local_infer.url")
				} else {
					nextSaved.LocalInfer.URL = u
					nextSaved.ExplicitSet["local_infer.url"] = true
				}
			}
		}
		if req.LocalInfer.APIKey != nil {
			key := strings.TrimSpace(*req.LocalInfer.APIKey)
			if err := checkLockedSecret("local_infer.api_key", key); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if key != "" && !base.IsFieldLocked("local_infer.api_key") {
				nextSaved.LocalInfer.APIKey = key
				nextSaved.ExplicitSet["local_infer.api_key"] = true
			}
		}
	}

	if req.LLM != nil {
		if req.LLM.Provider != nil {
			p := strings.ToLower(strings.TrimSpace(*req.LLM.Provider))
			if err := validateSettingsCloudProvider("llm.provider", p, true); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			effSubmitted := config.NormalizeCloudProvider(p)
			if err := checkLockedString("llm.provider", effSubmitted, curEff.EffectiveLLMProvider()); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("llm.provider") {
				if effSubmitted == base.EffectiveLLMProvider() {
					nextSaved.LLM.Provider = ""
					delete(nextSaved.ExplicitSet, "llm.provider")
				} else {
					nextSaved.LLM.Provider = effSubmitted
					nextSaved.ExplicitSet["llm.provider"] = true
				}
			}
		}
		if req.LLM.BaseURL != nil {
			u := strings.TrimSpace(*req.LLM.BaseURL)
			if err := validateSettingsHTTPURL("llm.base_url", u); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			if err := checkLockedString("llm.base_url", u, strings.TrimSpace(curEff.LLMBaseURL)); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("llm.base_url") {
				if u == strings.TrimSpace(base.LLMBaseURL) {
					nextSaved.LLM.BaseURL = ""
					delete(nextSaved.ExplicitSet, "llm.base_url")
				} else {
					nextSaved.LLM.BaseURL = u
					nextSaved.ExplicitSet["llm.base_url"] = true
				}
			}
		}
		if req.LLM.APIKey != nil {
			key := strings.TrimSpace(*req.LLM.APIKey)
			if err := checkLockedSecret("llm.api_key", key); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if key != "" && !base.IsFieldLocked("llm.api_key") {
				nextSaved.LLM.APIKey = key
				nextSaved.ExplicitSet["llm.api_key"] = true
			}
		}
		if req.LLM.Model != nil {
			model := strings.TrimSpace(*req.LLM.Model)
			if err := checkLockedString("llm.model", model, strings.TrimSpace(curEff.LLMModel)); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("llm.model") {
				if model == strings.TrimSpace(base.LLMModel) {
					nextSaved.LLM.Model = ""
					delete(nextSaved.ExplicitSet, "llm.model")
				} else {
					nextSaved.LLM.Model = model
					nextSaved.ExplicitSet["llm.model"] = true
				}
			}
		}
		if req.LLM.ReasoningEffort != nil {
			re := strings.ToLower(strings.TrimSpace(*req.LLM.ReasoningEffort))
			if err := validateSettingsReasoningEffort("llm.reasoning_effort", re); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			if err := checkLockedString("llm.reasoning_effort", re, strings.TrimSpace(curEff.LLMReasoningEffort)); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("llm.reasoning_effort") {
				if re == strings.ToLower(strings.TrimSpace(base.LLMReasoningEffort)) {
					nextSaved.LLM.ReasoningEffort = ""
					delete(nextSaved.ExplicitSet, "llm.reasoning_effort")
				} else {
					nextSaved.LLM.ReasoningEffort = re
					nextSaved.ExplicitSet["llm.reasoning_effort"] = true
				}
			}
		}
	}

	var pendingCorrEnabled *bool
	if req.Correction != nil {
		if req.Correction.Enabled != nil {
			en := *req.Correction.Enabled
			if base.IsFieldLocked("correction.enabled") && en != curEff.CorrectionActive() {
				return PipelineSettingsResponse{}, validationErr("字段 correction.enabled 已被环境变量或启动参数锁定，无法在 Web 端修改")
			}
			if !base.IsFieldLocked("correction.enabled") {
				pendingCorrEnabled = new(en)
			}
		}
		if req.Correction.AudioGrounded != nil {
			ag := *req.Correction.AudioGrounded
			if base.IsFieldLocked("correction.audio_grounded") && ag != curEff.CorrectionAudioGrounded {
				return PipelineSettingsResponse{}, validationErr("字段 correction.audio_grounded 已被环境变量或启动参数锁定，无法在 Web 端修改")
			}
			if !base.IsFieldLocked("correction.audio_grounded") {
				if ag == base.CorrectionAudioGrounded {
					nextSaved.Correction.AudioGrounded = nil
					delete(nextSaved.ExplicitSet, "correction.audio_grounded")
				} else {
					nextSaved.Correction.AudioGrounded = new(ag)
					nextSaved.ExplicitSet["correction.audio_grounded"] = true
				}
			}
		}
		if req.Correction.AudioMode != nil {
			mode := strings.ToLower(strings.TrimSpace(*req.Correction.AudioMode))
			if mode == "" {
				mode = config.DefaultCorrectionAudioMode
			}
			if mode != "auto" && mode != "manual" {
				return PipelineSettingsResponse{}, validationErr("correction.audio_mode 必须是 auto 或 manual")
			}
			if err := checkLockedString("correction.audio_mode", mode, curEff.EffectiveCorrectionAudioMode()); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("correction.audio_mode") {
				if mode == base.EffectiveCorrectionAudioMode() {
					nextSaved.Correction.AudioMode = ""
					delete(nextSaved.ExplicitSet, "correction.audio_mode")
				} else {
					nextSaved.Correction.AudioMode = mode
					nextSaved.ExplicitSet["correction.audio_mode"] = true
				}
			}
		}
		if req.Correction.Provider != nil {
			p := strings.ToLower(strings.TrimSpace(*req.Correction.Provider))
			if err := validateSettingsCloudProvider("correction.provider", p, true); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			if err := checkLockedString("correction.provider", p, strings.ToLower(strings.TrimSpace(curEff.RawCorrectionProvider))); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("correction.provider") {
				if p == strings.ToLower(strings.TrimSpace(base.RawCorrectionProvider)) {
					nextSaved.Correction.Provider = ""
					delete(nextSaved.ExplicitSet, "correction.provider")
				} else {
					nextSaved.Correction.Provider = p
					nextSaved.ExplicitSet["correction.provider"] = true
				}
			}
		}
		if req.Correction.BaseURL != nil {
			u := strings.TrimSpace(*req.Correction.BaseURL)
			if err := validateSettingsHTTPURL("correction.base_url", u); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			if err := checkLockedString("correction.base_url", u, strings.TrimSpace(curEff.RawCorrectionBaseURL)); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("correction.base_url") {
				if u == strings.TrimSpace(base.RawCorrectionBaseURL) {
					nextSaved.Correction.BaseURL = ""
					delete(nextSaved.ExplicitSet, "correction.base_url")
				} else {
					nextSaved.Correction.BaseURL = u
					nextSaved.ExplicitSet["correction.base_url"] = true
				}
			}
		}
		if req.Correction.APIKey != nil {
			key := strings.TrimSpace(*req.Correction.APIKey)
			if err := checkLockedSecret("correction.api_key", key); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if key != "" && !base.IsFieldLocked("correction.api_key") {
				nextSaved.Correction.APIKey = key
				nextSaved.ExplicitSet["correction.api_key"] = true
			}
		}
		if req.Correction.Model != nil {
			model := strings.TrimSpace(*req.Correction.Model)
			if err := checkLockedString("correction.model", model, strings.TrimSpace(curEff.RawCorrectionModel)); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("correction.model") {
				if model == strings.TrimSpace(base.RawCorrectionModel) {
					nextSaved.Correction.Model = ""
					delete(nextSaved.ExplicitSet, "correction.model")
				} else {
					nextSaved.Correction.Model = model
					nextSaved.ExplicitSet["correction.model"] = true
				}
			}
		}
		if req.Correction.ReasoningEffort != nil {
			re := strings.ToLower(strings.TrimSpace(*req.Correction.ReasoningEffort))
			if err := validateSettingsReasoningEffort("correction.reasoning_effort", re); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
			if err := checkLockedString("correction.reasoning_effort", re, strings.TrimSpace(curEff.CorrectionReasoningEffort)); err != nil {
				return PipelineSettingsResponse{}, err
			}
			if !base.IsFieldLocked("correction.reasoning_effort") {
				if re == strings.ToLower(strings.TrimSpace(base.CorrectionReasoningEffort)) {
					nextSaved.Correction.ReasoningEffort = ""
					delete(nextSaved.ExplicitSet, "correction.reasoning_effort")
				} else {
					nextSaved.Correction.ReasoningEffort = re
					nextSaved.ExplicitSet["correction.reasoning_effort"] = true
				}
			}
		}
	}

	if pendingASRMode != "" {
		// Preserve an explicit "disabled" override in DB (unlike empty provider "",
		// explicit "disabled" disables loopback local-infer auto-discovery), only
		// clearing DB when the submitted mode already matches an explicit YAML asr.provider.
		if pendingASRMode == base.EffectiveASRProvider() && base.FieldSource("asr_mode") == "yaml" {
			nextSaved.ASRMode = ""
			delete(nextSaved.ExplicitSet, "asr_mode")
		} else {
			nextSaved.ASRMode = pendingASRMode
			nextSaved.ExplicitSet["asr_mode"] = true
		}
	}

	if pendingCorrEnabled != nil {
		probeSaved := nextSaved.Clone()
		delete(probeSaved.ExplicitSet, "correction.enabled")
		probeSaved.Correction.Enabled = nil
		implicitCorr := mergePipelineConfig(base, probeSaved).CorrectionActive()
		if *pendingCorrEnabled == implicitCorr {
			nextSaved.Correction.Enabled = nil
			delete(nextSaved.ExplicitSet, "correction.enabled")
		} else {
			nextSaved.Correction.Enabled = new(*pendingCorrEnabled)
			nextSaved.ExplicitSet["correction.enabled"] = true
		}
	}

	nextEffective := mergePipelineConfig(base, nextSaved)

	// Bind saved secrets to their original origin (scheme + host + port) so an
	// authenticated PUT cannot redirect a previously saved key to another origin
	// without explicitly supplying a new key.
	seedKeyProvided := req.SeedASR != nil && req.SeedASR.APIKey != nil && strings.TrimSpace(*req.SeedASR.APIKey) != ""
	if strings.TrimSpace(curEff.EffectiveSeedASRAPIKey()) != "" && !seedKeyProvided {
		if !sameOriginURL(curEff.EffectiveSeedASRBaseURL(), nextEffective.EffectiveSeedASRBaseURL()) {
			return PipelineSettingsResponse{}, validationErr("修改 seed_asr.base_url 的源站时必须同时重新填写 seed_asr.api_key，禁止跨源复用已保存密钥")
		}
	}

	liKeyProvided := req.LocalInfer != nil && req.LocalInfer.APIKey != nil && strings.TrimSpace(*req.LocalInfer.APIKey) != ""
	if strings.TrimSpace(curEff.LocalInferAPIKey) != "" && !liKeyProvided {
		curLIURL := cmp.Or(curEff.NormalizedLocalInferURL(), config.DefaultLocalInferLoopbackURL)
		nextLIURL := cmp.Or(nextEffective.NormalizedLocalInferURL(), config.DefaultLocalInferLoopbackURL)
		if !sameOriginURL(curLIURL, nextLIURL) {
			return PipelineSettingsResponse{}, validationErr("修改 local_infer.url 的源站时必须同时重新填写 local_infer.api_key，禁止跨源复用已保存密钥")
		}
	}

	llmKeyProvided := req.LLM != nil && req.LLM.APIKey != nil && strings.TrimSpace(*req.LLM.APIKey) != ""
	curLLMOrig := effectiveProviderOriginURL(curEff.EffectiveLLMProvider(), curEff.LLMBaseURL)
	nextLLMOrig := effectiveProviderOriginURL(nextEffective.EffectiveLLMProvider(), nextEffective.LLMBaseURL)
	if strings.TrimSpace(curEff.LLMAPIKey) != "" && curLLMOrig != "" && nextLLMOrig != "" && !llmKeyProvided {
		if !sameProviderAndOrigin(curEff.EffectiveLLMProvider(), curEff.LLMBaseURL, nextEffective.EffectiveLLMProvider(), nextEffective.LLMBaseURL) {
			return PipelineSettingsResponse{}, validationErr("修改 llm.provider 或 llm.base_url 的源站时必须同时重新填写 llm.api_key，禁止跨提供商或跨源复用已保存密钥")
		}
	}

	corrKeyProvided := req.Correction != nil && req.Correction.APIKey != nil && strings.TrimSpace(*req.Correction.APIKey) != ""
	curCorrOrig := effectiveProviderOriginURL(curEff.EffectiveCorrectionProvider(), curEff.EffectiveCorrectionBaseURL())
	nextCorrOrig := effectiveProviderOriginURL(nextEffective.EffectiveCorrectionProvider(), nextEffective.EffectiveCorrectionBaseURL())
	if strings.TrimSpace(curEff.RawCorrectionAPIKey) != "" && curCorrOrig != "" && nextCorrOrig != "" && !corrKeyProvided {
		if !sameProviderAndOrigin(curEff.EffectiveCorrectionProvider(), curEff.EffectiveCorrectionBaseURL(), nextEffective.EffectiveCorrectionProvider(), nextEffective.EffectiveCorrectionBaseURL()) {
			return PipelineSettingsResponse{}, validationErr("修改精校模型提供商或源站时必须同时重新填写 correction.api_key，禁止跨提供商或跨源复用已保存密钥")
		}
	}

	curEmbOrig := effectiveProviderOriginURL(curEff.EffectiveEmbeddingProvider(), curEff.EffectiveEmbeddingBaseURL())
	nextEmbOrig := effectiveProviderOriginURL(nextEffective.EffectiveEmbeddingProvider(), nextEffective.EffectiveEmbeddingBaseURL())
	if (curEff.EmbeddingEnabled() || nextEffective.EmbeddingEnabled()) && strings.TrimSpace(curEff.RawEmbeddingAPIKey) != "" &&
		curEmbOrig != "" && nextEmbOrig != "" {
		if !sameProviderAndOrigin(curEff.EffectiveEmbeddingProvider(), curEff.EffectiveEmbeddingBaseURL(), nextEffective.EffectiveEmbeddingProvider(), nextEffective.EffectiveEmbeddingBaseURL()) {
			return PipelineSettingsResponse{}, validationErr("当前 Embedding 继承基础 LLM 配置且使用独立配置的 embedding.api_key，修改 llm.provider 或 llm.base_url 源站前请先在配置文件中显式固定 embedding.provider 与 embedding.base_url，禁止跨提供商或跨源复用已保存密钥")
		}
	}

	// Cross-field validation on the effective merged config.
	switch nextEffective.EffectiveASRProvider() {
	case "seed_asr":
		if strings.TrimSpace(nextEffective.EffectiveSeedASRAPIKey()) == "" {
			return PipelineSettingsResponse{}, validationErr("启用 Seed-ASR 2.0（档位 1）时必须填写火山引擎 API Key")
		}
	case "local_infer":
		if u := strings.TrimSpace(nextEffective.NormalizedLocalInferURL()); u != "" {
			if err := validateSettingsHTTPURL("local_infer.url", u); err != nil {
				return PipelineSettingsResponse{}, validationErr("%v", err)
			}
		}
	}

	if nextEffective.LLMEnabled() {
		needLLMBase := providerNeedsBaseURL(nextEffective.EffectiveLLMProvider())
		if (needLLMBase && strings.TrimSpace(nextEffective.LLMBaseURL) == "") ||
			strings.TrimSpace(nextEffective.LLMAPIKey) == "" ||
			strings.TrimSpace(nextEffective.LLMModel) == "" {
			if !needLLMBase {
				return PipelineSettingsResponse{}, validationErr("配置 Gemini LLM 时需填写 API Key 与 Model（Base URL 可留空直连 AI Studio）")
			}
			return PipelineSettingsResponse{}, validationErr("配置 LLM 时需同时填写 Base URL、API Key 与 Model")
		}
	}

	if nextEffective.EmbeddingEnabled() {
		needEmbBase := providerNeedsBaseURL(nextEffective.EffectiveEmbeddingProvider())
		if (needEmbBase && strings.TrimSpace(nextEffective.EmbeddingBaseURL) == "") ||
			strings.TrimSpace(nextEffective.EmbeddingAPIKey) == "" {
			return PipelineSettingsResponse{}, validationErr("当前已启用 Embedding（%s），修改 LLM 配置后需保证 Embedding 仍有有效的 Base URL 与 API Key", nextEffective.EmbeddingModel)
		}
	}

	if nextEffective.CorrectionActive() {
		needCorrBase := providerNeedsBaseURL(nextEffective.EffectiveCorrectionProvider())
		if (needCorrBase && strings.TrimSpace(nextEffective.CorrectionBaseURL) == "") ||
			strings.TrimSpace(nextEffective.CorrectionAPIKey) == "" ||
			strings.TrimSpace(nextEffective.CorrectionModel) == "" {
			if nextEffective.CorrectionAudioGrounded {
				return PipelineSettingsResponse{}, validationErr("开启音频精校（档位 3）前请先填写基础 LLM 配置或单独指定精校模型参数（跨提供商需单独填写 API Key 与 Model）")
			}
			return PipelineSettingsResponse{}, validationErr("启用错字校对时需配置有效的 LLM 或单独填写精校参数（跨提供商或跨源 Base URL 需单独填写 API Key）")
		}
	} else if nextEffective.CorrectionAudioGrounded {
		return PipelineSettingsResponse{}, validationErr("开启音频精校（档位 3）时必须同时保持错字校对为开启状态")
	}

	var commit func()
	if m.applyHook != nil {
		var err error
		commit, err = m.applyHook(nextEffective)
		if err != nil {
			return PipelineSettingsResponse{}, validationErr("应用运行时配置失败：%v", err)
		}
	}

	updatedAt, err := m.store.SaveRuntimePipelineSettings(ctx, nextSaved, m.now())
	if err != nil {
		return PipelineSettingsResponse{}, err
	}

	m.saved = nextSaved
	m.effective = nextEffective
	m.updatedAt = updatedAt
	if commit != nil {
		commit()
	}

	// Build response without holding mu recursively.
	return m.snapshotLocked(), nil
}

func (m *PipelineSettingsManager) snapshotLocked() PipelineSettingsResponse {
	// Release-free snapshot helper: copies fields while mu is held by caller.
	base := m.baseCfg
	saved := m.saved.Clone()
	eff := m.effective
	updatedAt := m.updatedAt
	mon := m.localInferMonitor
	ops := m.localInferOps

	// Reuse Snapshot logic on copied values.
	tmp := &PipelineSettingsManager{
		baseCfg:           base,
		saved:             saved,
		effective:         eff,
		updatedAt:         updatedAt,
		localInferMonitor: mon,
		localInferOps:     ops,
	}
	return tmp.Snapshot()
}

func (m *PipelineSettingsManager) TestConnectivity(ctx context.Context, req PipelineTestRequest) (PipelineTestResponse, error) {
	target := strings.ToLower(strings.TrimSpace(req.Target))
	switch target {
	case "seed_asr", "local_infer", "llm", "correction":
	default:
		return PipelineTestResponse{}, validationErr("target 必须是 seed_asr、local_infer、llm 或 correction")
	}

	m.mu.RLock()
	eff := m.effective
	base := m.baseCfg
	client := m.httpClient
	m.mu.RUnlock()

	start := time.Now()
	switch target {
	case "local_infer":
		return m.testLocalInfer(ctx, eff, req.LocalInfer, client, start), nil
	case "seed_asr":
		return m.testSeedASR(ctx, eff, base, req.SeedASR, client, start), nil
	case "llm":
		return m.testLLM(ctx, eff, base, req.LLM, client, start), nil
	case "correction":
		return m.testCorrection(ctx, eff, base, req.LLM, req.Correction, client, start), nil
	default:
		return PipelineTestResponse{}, validationErr("不支持的测试目标 %q", req.Target)
	}
}

func (m *PipelineSettingsManager) testLocalInfer(
	ctx context.Context,
	eff config.Config,
	ov *LocalInferSettingsUpdate,
	client *http.Client,
	start time.Time,
) PipelineTestResponse {
	rawURL := cmp.Or(eff.NormalizedLocalInferURL(), config.DefaultLocalInferLoopbackURL)
	if ov != nil && ov.URL != nil && strings.TrimSpace(*ov.URL) != "" {
		rawURL = normalizeSubmittedLocalInferURL(*ov.URL)
	}
	if err := validateSettingsHTTPURL("local_infer.url", rawURL); err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "local_infer",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
		}
	}

	probeClient := client
	if probeClient == nil {
		probeClient = &http.Client{
			Timeout: provider.DefaultLocalInferRemoteProbeTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	health, err := provider.ProbeLocalInferHealthDetail(ctx, rawURL, probeClient)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "local_infer",
			LatencyMs: latency,
			Message:   fmt.Sprintf("连接本地推理节点失败（%s）：%s。请确认 heard-local-infer 已启动且地址可达。", rawURL, classifyLocalInferChineseError(err)),
		}
	}

	backendDesc := cmp.Or(health.ASRBackend, "local-infer")
	deviceDesc := cmp.Or(health.Device, "CPU")
	msg := fmt.Sprintf("连接成功：heard-local-infer 在线（设备：%s · 后端：%s", deviceDesc, backendDesc)
	if health.AlignerBackend != "" {
		msg += fmt.Sprintf(" · 词级对齐：%s", health.AlignerBackend)
	}
	msg += "）"
	details := map[string]any{
		"url":              rawURL,
		"device":           health.Device,
		"asr_backend":      health.ASRBackend,
		"diarizer_backend": health.DiarizerBackend,
		"models_loaded":    health.ModelsLoaded,
	}
	if health.AlignerBackend != "" {
		details["aligner_backend"] = health.AlignerBackend
	}
	return PipelineTestResponse{
		OK:        true,
		Target:    "local_infer",
		LatencyMs: latency,
		Message:   msg,
		Details:   details,
	}
}

func (m *PipelineSettingsManager) testSeedASR(
	ctx context.Context,
	eff config.Config,
	base config.Config,
	ov *SeedASRSettingsUpdate,
	client *http.Client,
	start time.Time,
) PipelineTestResponse {
	savedKey := strings.TrimSpace(eff.EffectiveSeedASRAPIKey())
	savedURL := strings.TrimRight(strings.TrimSpace(eff.EffectiveSeedASRBaseURL()), "/")
	apiKey := savedKey
	resourceID := eff.EffectiveSeedASRResourceID()
	baseURL := savedURL
	reusingSavedKey := savedKey != ""

	if ov != nil {
		if ov.APIKey != nil && strings.TrimSpace(*ov.APIKey) != "" {
			apiKey = strings.TrimSpace(*ov.APIKey)
			reusingSavedKey = false
		}
		if ov.ResourceID != nil && strings.TrimSpace(*ov.ResourceID) != "" {
			resourceID = strings.TrimSpace(*ov.ResourceID)
		}
		if ov.BaseURL != nil && strings.TrimSpace(*ov.BaseURL) != "" {
			baseURL = strings.TrimRight(strings.TrimSpace(*ov.BaseURL), "/")
		}
	}
	if apiKey == "" {
		return PipelineTestResponse{
			OK:        false,
			Target:    "seed_asr",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   "请先填写火山引擎 Seed-ASR 2.0 API Key（未保存已有密钥）。",
		}
	}
	if err := validateSettingsHTTPURL("seed_asr.base_url", baseURL); err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "seed_asr",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
		}
	}
	if reusingSavedKey {
		if base.IsFieldLocked("seed_asr.base_url") && baseURL != savedURL {
			return PipelineTestResponse{
				OK:        false,
				Target:    "seed_asr",
				LatencyMs: time.Since(start).Milliseconds(),
				Message:   "seed_asr.base_url 已被环境变量锁定，复用已保存密钥时不允许覆盖测试地址。",
			}
		}
		if !sameOriginURL(savedURL, baseURL) {
			return PipelineTestResponse{
				OK:        false,
				Target:    "seed_asr",
				LatencyMs: time.Since(start).Milliseconds(),
				Message:   "跨源测试 seed_asr.base_url 时必须显式填写 API Key，禁止将已保存密钥发送到其他源站。",
			}
		}
	}

	seedClient, err := provider.NewSeedASR(provider.SeedASRConfig{
		BaseURL:    baseURL,
		APIKey:     apiKey,
		ResourceID: resourceID,
		Timeout:    15 * time.Second,
		HTTPClient: noRedirectProbeClient(client, 15*time.Second),
	})
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "seed_asr",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   fmt.Sprintf("Seed-ASR 配置无效：%s", redactProbeSecret(err.Error(), apiKey)),
		}
	}

	err = seedClient.ProbeAuth(ctx)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "seed_asr",
			LatencyMs: latency,
			Message:   classifySeedASRChineseError(err, resourceID, apiKey),
		}
	}

	return PipelineTestResponse{
		OK:        true,
		Target:    "seed_asr",
		LatencyMs: latency,
		Message:   fmt.Sprintf("连接与鉴权通过：火山引擎 Seed-ASR 2.0（%s）可正常访问，未创建计费任务。", resourceID),
		Details: map[string]any{
			"resource_id": resourceID,
			"base_url":    baseURL,
		},
	}
}

func (m *PipelineSettingsManager) testLLM(
	ctx context.Context,
	eff config.Config,
	base config.Config,
	ov *LLMSettingsUpdate,
	client *http.Client,
	start time.Time,
) PipelineTestResponse {
	savedProvider := eff.EffectiveLLMProvider()
	savedURL := strings.TrimSpace(eff.LLMBaseURL)
	savedKey := strings.TrimSpace(eff.LLMAPIKey)
	llmProvider := savedProvider
	baseURL := savedURL
	apiKey := savedKey
	model := strings.TrimSpace(eff.LLMModel)
	reasoningEffort := strings.TrimSpace(eff.LLMReasoningEffort)
	reusingSavedKey := savedKey != ""

	if ov != nil {
		if ov.Provider != nil {
			rawProv := strings.ToLower(strings.TrimSpace(*ov.Provider))
			if err := validateSettingsCloudProvider("llm.provider", rawProv, true); err != nil {
				return PipelineTestResponse{
					OK:        false,
					Target:    "llm",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   err.Error(),
				}
			}
			llmProvider = config.NormalizeCloudProvider(rawProv)
		}
		if ov.BaseURL != nil {
			baseURL = strings.TrimSpace(*ov.BaseURL)
		}
		if ov.APIKey != nil && strings.TrimSpace(*ov.APIKey) != "" {
			apiKey = strings.TrimSpace(*ov.APIKey)
			reusingSavedKey = false
		}
		if ov.Model != nil {
			model = strings.TrimSpace(*ov.Model)
		}
		if ov.ReasoningEffort != nil {
			reasoningEffort = strings.ToLower(strings.TrimSpace(*ov.ReasoningEffort))
		}
	}
	needBase := providerNeedsBaseURL(llmProvider)
	if (needBase && baseURL == "") || apiKey == "" || model == "" {
		msg := "测试 LLM 连接前请先补全 Base URL、API Key 与 Model。"
		if !needBase {
			msg = "测试 Gemini LLM 连接前请先补全 API Key 与 Model（Base URL 可留空直连 AI Studio）。"
		}
		return PipelineTestResponse{
			OK:        false,
			Target:    "llm",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   msg,
		}
	}
	if err := validateSettingsHTTPURL("llm.base_url", baseURL); err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "llm",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
		}
	}
	if reusingSavedKey {
		if base.IsFieldLocked("llm.provider") && llmProvider != savedProvider {
			return PipelineTestResponse{
				OK:        false,
				Target:    "llm",
				LatencyMs: time.Since(start).Milliseconds(),
				Message:   "llm.provider 已被环境变量锁定，复用已保存密钥时不允许切换提供商测试。",
			}
		}
		if base.IsFieldLocked("llm.base_url") && baseURL != savedURL {
			return PipelineTestResponse{
				OK:        false,
				Target:    "llm",
				LatencyMs: time.Since(start).Milliseconds(),
				Message:   "llm.base_url 已被环境变量锁定，复用已保存密钥时不允许覆盖测试地址。",
			}
		}
		savedOrig := effectiveProviderOriginURL(savedProvider, savedURL)
		if savedOrig != "" && !sameProviderAndOrigin(savedProvider, savedURL, llmProvider, baseURL) {
			return PipelineTestResponse{
				OK:        false,
				Target:    "llm",
				LatencyMs: time.Since(start).Milliseconds(),
				Message:   "切换提供商或跨源测试 llm.base_url 时必须显式填写 API Key，禁止将已保存密钥发送到其他提供商或源站。",
			}
		}
	}
	if err := validateSettingsReasoningEffort("llm.reasoning_effort", reasoningEffort); err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "llm",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
		}
	}

	probeCfg := eff
	probeCfg.LLMProvider = llmProvider
	probeCfg.LLMBaseURL = baseURL
	probeCfg.LLMAPIKey = apiKey
	probeCfg.LLMModel = model
	probeCfg.LLMReasoningEffort = reasoningEffort

	llmClient, err := provider.NewLLMClient(provider.LLMClientConfig{
		Provider:        llmProvider,
		BaseURL:         baseURL,
		APIKey:          apiKey,
		Model:           model,
		ReasoningEffort: probeCfg.EffectiveLLMReasoningEffort(),
		Timeout:         20 * time.Second,
		HTTPClient:      noRedirectProbeClient(client, 20*time.Second),
	})
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "llm",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   fmt.Sprintf("LLM 配置无效：%s", redactProbeSecret(err.Error(), apiKey)),
		}
	}

	err = llmClient.Probe(ctx, nil, "")
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "llm",
			LatencyMs: latency,
			Message:   classifyLLMChineseError(err, model, false, apiKey),
		}
	}

	return PipelineTestResponse{
		OK:        true,
		Target:    "llm",
		LatencyMs: latency,
		Message:   fmt.Sprintf("LLM 连接测试通过（提供商：%s · 模型：%s）。", llmProvider, model),
		Details: map[string]any{
			"provider": llmProvider,
			"model":    model,
		},
	}
}

func (m *PipelineSettingsManager) testCorrection(
	ctx context.Context,
	eff config.Config,
	base config.Config,
	llmOv *LLMSettingsUpdate,
	corrOv *CorrectionSettingsUpdate,
	client *http.Client,
	start time.Time,
) PipelineTestResponse {
	savedLLMProvider := eff.EffectiveLLMProvider()
	savedLLMURL := strings.TrimSpace(eff.LLMBaseURL)
	savedLLMKey := strings.TrimSpace(eff.LLMAPIKey)
	savedCorrRawProvider := strings.ToLower(strings.TrimSpace(eff.RawCorrectionProvider))
	savedCorrEffProvider := eff.EffectiveCorrectionProvider()
	savedCorrRawURL := strings.TrimSpace(eff.RawCorrectionBaseURL)
	savedCorrEffURL := strings.TrimSpace(eff.EffectiveCorrectionBaseURL())
	savedCorrRawKey := strings.TrimSpace(eff.RawCorrectionAPIKey)

	llmKeyProvided := llmOv != nil && llmOv.APIKey != nil && strings.TrimSpace(*llmOv.APIKey) != ""
	corrKeyProvided := corrOv != nil && corrOv.APIKey != nil && strings.TrimSpace(*corrOv.APIKey) != ""

	probeCfg := eff
	if llmOv != nil {
		if llmOv.Provider != nil {
			rawProv := strings.ToLower(strings.TrimSpace(*llmOv.Provider))
			if err := validateSettingsCloudProvider("llm.provider", rawProv, true); err != nil {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   err.Error(),
				}
			}
			probeCfg.LLMProvider = config.NormalizeCloudProvider(rawProv)
		}
		if llmOv.BaseURL != nil {
			probeCfg.LLMBaseURL = strings.TrimSpace(*llmOv.BaseURL)
		}
		if llmKeyProvided {
			probeCfg.LLMAPIKey = strings.TrimSpace(*llmOv.APIKey)
		}
		if llmOv.Model != nil {
			probeCfg.LLMModel = strings.TrimSpace(*llmOv.Model)
		}
		if llmOv.ReasoningEffort != nil {
			probeCfg.LLMReasoningEffort = strings.ToLower(strings.TrimSpace(*llmOv.ReasoningEffort))
		}
	}

	probeCfg.CorrectionProvider = savedCorrRawProvider
	probeCfg.CorrectionBaseURL = savedCorrRawURL
	probeCfg.CorrectionAPIKey = savedCorrRawKey
	probeCfg.CorrectionModel = strings.TrimSpace(eff.RawCorrectionModel)

	if corrOv != nil {
		if corrOv.Provider != nil {
			rawProv := strings.ToLower(strings.TrimSpace(*corrOv.Provider))
			if err := validateSettingsCloudProvider("correction.provider", rawProv, true); err != nil {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   err.Error(),
				}
			}
			probeCfg.CorrectionProvider = rawProv
		}
		if corrOv.AudioGrounded != nil {
			probeCfg.CorrectionAudioGrounded = *corrOv.AudioGrounded
		}
		if corrOv.BaseURL != nil {
			probeCfg.CorrectionBaseURL = strings.TrimSpace(*corrOv.BaseURL)
		}
		if corrKeyProvided {
			probeCfg.CorrectionAPIKey = strings.TrimSpace(*corrOv.APIKey)
		}
		if corrOv.Model != nil {
			probeCfg.CorrectionModel = strings.TrimSpace(*corrOv.Model)
		}
		if corrOv.ReasoningEffort != nil {
			probeCfg.CorrectionReasoningEffort = strings.ToLower(strings.TrimSpace(*corrOv.ReasoningEffort))
		}
	}

	corrProvider := probeCfg.EffectiveCorrectionProvider()
	baseURL := probeCfg.EffectiveCorrectionBaseURL()
	apiKey := probeCfg.EffectiveCorrectionAPIKey()
	model := probeCfg.EffectiveCorrectionModel()
	reasoningEffort := probeCfg.EffectiveCorrectionReasoningEffort()
	audioGrounded := probeCfg.CorrectionAudioGrounded

	needBase := providerNeedsBaseURL(corrProvider)
	if (needBase && baseURL == "") || apiKey == "" || model == "" {
		msg := "测试精校模型前请先配置基础 LLM 或在精校覆盖项中补全 Base URL、API Key 与 Model。"
		if !needBase {
			msg = "测试 Gemini 精校模型前请先补全 API Key 与 Model（跨提供商覆盖不继承基础 LLM 密钥，Base URL 可留空直连 AI Studio）。"
		}
		return PipelineTestResponse{
			OK:        false,
			Target:    "correction",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   msg,
		}
	}
	if err := validateSettingsHTTPURL("correction.base_url", baseURL); err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "correction",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
		}
	}

	// Enforce provider + origin binding & env_locked checks whenever a saved key (explicit
	// correction key or inherited LLM key) is being reused for the probe.
	if !corrKeyProvided {
		reusingSavedExplicitCorrKey := savedCorrRawKey != ""
		reusingSavedInheritedLLMKey := savedCorrRawKey == "" && !llmKeyProvided && savedLLMKey != ""
		if reusingSavedExplicitCorrKey {
			if base.IsFieldLocked("correction.provider") && corrOv != nil && corrOv.Provider != nil &&
				strings.ToLower(strings.TrimSpace(*corrOv.Provider)) != savedCorrRawProvider {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "correction.provider 已被环境变量锁定，复用已保存密钥时不允许切换提供商测试。",
				}
			}
			if base.IsFieldLocked("correction.base_url") && corrOv != nil && corrOv.BaseURL != nil && strings.TrimSpace(*corrOv.BaseURL) != savedCorrRawURL {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "correction.base_url 已被环境变量锁定，复用已保存密钥时不允许覆盖测试地址。",
				}
			}
			savedCorrOrig := effectiveProviderOriginURL(savedCorrEffProvider, savedCorrEffURL)
			if savedCorrOrig != "" && !sameProviderAndOrigin(savedCorrEffProvider, savedCorrEffURL, corrProvider, baseURL) {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "切换提供商或跨源测试精校模型时必须显式填写 correction.api_key，禁止将已保存密钥发送到其他提供商或源站。",
				}
			}
		} else if reusingSavedInheritedLLMKey {
			if base.IsFieldLocked("llm.provider") && llmOv != nil && llmOv.Provider != nil &&
				config.NormalizeCloudProvider(*llmOv.Provider) != savedLLMProvider {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "llm.provider 已被环境变量锁定，复用已保存密钥时不允许切换提供商测试。",
				}
			}
			if base.IsFieldLocked("llm.base_url") && llmOv != nil && llmOv.BaseURL != nil && strings.TrimSpace(*llmOv.BaseURL) != savedLLMURL {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "llm.base_url 已被环境变量锁定，复用已保存密钥时不允许覆盖测试地址。",
				}
			}
			if base.IsFieldLocked("correction.provider") && corrOv != nil && corrOv.Provider != nil &&
				strings.ToLower(strings.TrimSpace(*corrOv.Provider)) != savedCorrRawProvider {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "correction.provider 已被环境变量锁定，复用已保存密钥时不允许切换提供商测试。",
				}
			}
			if base.IsFieldLocked("correction.base_url") && corrOv != nil && corrOv.BaseURL != nil && strings.TrimSpace(*corrOv.BaseURL) != savedCorrRawURL {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "correction.base_url 已被环境变量锁定，复用已保存密钥时不允许覆盖测试地址。",
				}
			}
			savedLLMOrig := effectiveProviderOriginURL(savedLLMProvider, savedLLMURL)
			if savedLLMOrig != "" && !sameProviderAndOrigin(savedLLMProvider, savedLLMURL, corrProvider, baseURL) {
				return PipelineTestResponse{
					OK:        false,
					Target:    "correction",
					LatencyMs: time.Since(start).Milliseconds(),
					Message:   "切换提供商或跨源测试精校模型时必须显式填写 API Key，禁止将已保存密钥发送到其他提供商或源站。",
				}
			}
		}
	}

	if err := validateSettingsReasoningEffort("correction.reasoning_effort", probeCfg.CorrectionReasoningEffort); err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "correction",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   err.Error(),
		}
	}

	corrClient, err := provider.NewLLMClient(provider.LLMClientConfig{
		Provider:        corrProvider,
		BaseURL:         baseURL,
		APIKey:          apiKey,
		Model:           model,
		ReasoningEffort: reasoningEffort,
		Timeout:         20 * time.Second,
		HTTPClient:      noRedirectProbeClient(client, 20*time.Second),
	})
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "correction",
			LatencyMs: time.Since(start).Milliseconds(),
			Message:   fmt.Sprintf("精校模型配置无效：%s", redactProbeSecret(err.Error(), apiKey)),
		}
	}

	var audioData []byte
	var audioFormat string
	if audioGrounded {
		audioData = provider.SilentProbeOggOpusBytes()
		audioFormat = provider.DefaultAudioGroundedFormat
	}
	err = corrClient.Probe(ctx, audioData, audioFormat)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return PipelineTestResponse{
			OK:        false,
			Target:    "correction",
			LatencyMs: latency,
			Message:   classifyLLMChineseError(err, model, audioGrounded, apiKey),
		}
	}

	msg := fmt.Sprintf("纯文本校对模型连接测试通过（提供商：%s · 模型：%s）。", corrProvider, model)
	if audioGrounded {
		if corrProvider == config.CloudProviderGemini {
			msg = fmt.Sprintf("多模态音频精校测试通过（Gemini 原生，模型：%s，支持 audio/ogg 原生音频输入）。", model)
		} else {
			msg = fmt.Sprintf("多模态音频精校测试通过（模型：%s，支持 input_audio 音频输入）。", model)
		}
	}
	return PipelineTestResponse{
		OK:        true,
		Target:    "correction",
		LatencyMs: latency,
		Message:   msg,
		Details: map[string]any{
			"provider":       corrProvider,
			"model":          model,
			"audio_grounded": audioGrounded,
		},
	}
}

func redactProbeSecret(msg string, secrets ...string) string {
	out := msg
	for _, s := range secrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = strings.ReplaceAll(out, trimmed, "[REDACTED]")
		}
	}
	return truncateProbeMsg(out, 240)
}

func truncateProbeMsg(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "..."
}

func classifyLocalInferChineseError(err error) string {
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "connection refused"):
		return "连接被拒绝（connection refused）"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "请求超时"
	case strings.Contains(lower, "no such host"):
		return "域名/主机无法解析"
	case strings.Contains(lower, "unexpected service identity"):
		return "目标端口运行的服务不是 heard-local-infer"
	default:
		return truncateProbeMsg(err.Error(), 180)
	}
}

func classifySeedASRChineseError(err error, resourceID, apiKey string) string {
	if apiErr, ok := errors.AsType[*provider.APIError](err); ok {
		switch apiErr.StatusCode {
		case http.StatusUnauthorized:
			return "鉴权失败（401）：API Key 无效或未授权，请检查火山引擎控制台中的 API Key。"
		case http.StatusForbidden:
			return fmt.Sprintf("权限不足（403）：当前账号未开通资源 %s 或配额已耗尽。", resourceID)
		case http.StatusTooManyRequests:
			return "触发限流（429）：请稍后重试。"
		default:
			return fmt.Sprintf("Seed-ASR 接口返回异常（HTTP %d）：%s", apiErr.StatusCode, redactProbeSecret(apiErr.Body, apiKey))
		}
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") {
		return "连接火山引擎 Seed-ASR 超时，请检查服务器外网连通性。"
	}
	return fmt.Sprintf("连接火山引擎 Seed-ASR 失败：%s", redactProbeSecret(err.Error(), apiKey))
}

func classifyLLMChineseError(err error, model string, audioGrounded bool, apiKey string) string {
	if apiErr, ok := errors.AsType[*provider.APIError](err); ok {
		bodyLower := strings.ToLower(apiErr.Body)
		if audioGrounded && apiErr.StatusCode == http.StatusBadRequest &&
			(strings.Contains(bodyLower, "input_audio") || strings.Contains(bodyLower, "audio") || strings.Contains(bodyLower, "multimodal") || strings.Contains(bodyLower, "unsupported")) {
			return fmt.Sprintf("多模态音频测试失败（模型 %s 不支持 input_audio 音频输入）：请改用支持 Ogg Opus 音频输入的多模态模型（如通过 Gemini / OpenRouter 使用 gemini-2.5-flash / gemini-2.5-pro 等）。详情：%s", model, redactProbeSecret(apiErr.Body, apiKey))
		}
		switch apiErr.StatusCode {
		case http.StatusUnauthorized:
			return "鉴权失败（401）：API Key 无效或已过期。"
		case http.StatusForbidden:
			return "权限不足（403）：当前 Key 无权访问该模型或余额不足。"
		case http.StatusNotFound:
			return fmt.Sprintf("接口或模型不存在（404）：请检查 Base URL 与模型名 %q。", model)
		case http.StatusTooManyRequests:
			return "触发限流（429）：请稍后重试。"
		default:
			return fmt.Sprintf("模型接口返回异常（HTTP %d）：%s", apiErr.StatusCode, redactProbeSecret(apiErr.Body, apiKey))
		}
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") {
		return "请求模型接口超时，请检查 Base URL 与网络连通性。"
	}
	return fmt.Sprintf("连接模型接口失败：%s", redactProbeSecret(err.Error(), apiKey))
}

func (h *Handler) handleGetPipelineSettings(w http.ResponseWriter, _ *http.Request) {
	if h.pipelineSettings == nil {
		writeError(w, http.StatusNotFound, "pipeline settings API is not enabled")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, h.pipelineSettings.Snapshot())
}

func (h *Handler) handlePutPipelineSettings(w http.ResponseWriter, r *http.Request) {
	if h.pipelineSettings == nil {
		writeError(w, http.StatusNotFound, "pipeline settings API is not enabled")
		return
	}
	raw, ok := readJSONObjectBody(w, r, maxPipelineSettingsBodyBytes)
	if !ok {
		return
	}
	var req PipelineSettingsUpdateRequest
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式无效或包含不支持的配置字段")
		return
	}
	resp, err := h.pipelineSettings.Update(r.Context(), req)
	if err != nil {
		if valErr, ok := errors.AsType[*pipelineSettingsValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		h.logger.Error("update pipeline settings failed", "err", err)
		writeError(w, http.StatusInternalServerError, "保存配置失败")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleTestPipelineSettings(w http.ResponseWriter, r *http.Request) {
	if h.pipelineSettings == nil {
		writeError(w, http.StatusNotFound, "pipeline settings API is not enabled")
		return
	}
	raw, ok := readJSONObjectBody(w, r, maxPipelineSettingsBodyBytes)
	if !ok {
		return
	}
	var req PipelineTestRequest
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "测试请求体格式无效")
		return
	}
	resp, err := h.pipelineSettings.TestConnectivity(r.Context(), req)
	if err != nil {
		if valErr, ok := errors.AsType[*pipelineSettingsValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		h.logger.Error("test pipeline connectivity failed", "err", err)
		writeError(w, http.StatusInternalServerError, "连通性测试执行失败")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}
