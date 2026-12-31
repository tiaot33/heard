package config

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultListenAddr                = "127.0.0.1:4327"
	DefaultDataDir                   = "./data"
	DefaultInboxPollInterval         = 2 * time.Second
	DefaultMaxUploadBytes            = int64(512 << 20)
	DefaultLocalInferLoopbackURL     = "http://127.0.0.1:8090"
	DefaultLocalInferModel           = "heard-local-infer"
	DefaultLocalInferMaxWindow       = 10 * time.Minute
	DefaultLocalInferASRTimeout      = 10 * time.Minute
	DefaultASRLanguage               = "zh"
	DefaultSeedASRBaseURL            = "https://openspeech.bytedance.com/api/v3/auc/bigmodel"
	DefaultSeedASRResourceID         = "volc.seedasr.auc"
	DefaultPipelineWorkers           = 1
	DefaultPipelineLeaseTTL          = 5 * time.Minute
	MinPipelineLeaseTTL              = 10 * time.Millisecond
	DefaultPipelinePollInterval      = 2 * time.Second
	DefaultFFmpegBin                 = "ffmpeg"
	DefaultCloudProvider             = "openai_compat"
	CloudProviderOpenAICompat        = "openai_compat"
	CloudProviderGemini              = "gemini"
	DefaultGeminiBaseURL             = "https://generativelanguage.googleapis.com"
	DefaultCorrectionMaxWindowTokens = 32000
	DefaultCorrectionAudioMode       = "auto"
	DefaultVADMode                         = "auto"
	DefaultVADMinDuration                  = 20 * time.Minute
	DefaultVADSileroThreshold              = 0.5
	DefaultVADMinGap                       = 3 * time.Minute
	DefaultVADMaxEpisodeDuration           = 45 * time.Minute
	DefaultVADMinSpeechDuration            = 2 * time.Second
	DefaultVADPadding                      = 500 * time.Millisecond
	DefaultVADFFmpegNoiseDB                = -35.0
	DefaultVADNearfieldAbsDB               = -26.0
	DefaultVADNearfieldSNRDB               = 10.0
	DefaultVADNearfieldMinLoudDuration     = 400 * time.Millisecond
	DefaultVADNearfieldWindow              = 18 * time.Second
	DefaultVADNearfieldNoiseWindow         = 45 * time.Second
	DefaultOfflineBeanVADMinGap            = 75 * time.Second
	DefaultOfflineBeanVADMaxEpisodeDuration = 20 * time.Minute
	DefaultOfflineBeanVADMinSpeechDuration = 6 * time.Second
	DefaultShortEpisodeMaxDuration   = 60 * time.Second
	DefaultPlaudAPIBaseURL           = "https://platform.plaud.ai/developer/api"
	DefaultPlaudPollInterval         = 5 * time.Minute
	DefaultAnkerLarkBin              = "lark-cli"
	DefaultAnkerLarkOwnerIDs         = "me"
	DefaultAnkerLarkFilterMode       = "anker"
	DefaultAnkerLarkPollInterval     = 5 * time.Minute
	DefaultAnkerLarkCommandTimeout   = 30 * time.Second
	DefaultONNXThreads                = 1
	DefaultVoiceprintMode             = "auto"
	DefaultVoiceprintModelID          = "wespeaker-cnceleb-resnet34-lm-v1"
	DefaultVoiceprintHighThreshold    = 0.72
	DefaultVoiceprintLowThreshold    = 0.55
	DefaultVoiceprintMargin          = 0.08
	DefaultVoiceprintAutoBindSelf     = true
	DefaultVoiceprintMaxSamplesPerSpk = 20
	DefaultVoiceprintTimeout          = 2 * time.Minute
	DefaultStorageBackupKeepCount     = 7
)

var (
	defaultONNXBinCandidates = []string{
		"/opt/heard-onnx-helper/bin/heard-onnx-helper",
		"/usr/local/bin/heard-onnx-helper",
	}
	defaultSpeakerModelNames = []string{
		"cnceleb_resnet34_LM.onnx",
		"wespeaker.onnx",
		"speaker.onnx",
		"campplus.onnx",
	}
)

type ResolvedONNX struct {
	Bin          string
	VADModel     string
	SpeakerModel string
	Threads      int
}

// VADSourceOverride overrides episode-slicing thresholds for a specific source_type
// (e.g. compact defaults for offline_bean vs relaxed defaults for manual_import).
type VADSourceOverride struct {
	MinGap             *time.Duration
	MaxEpisodeDuration *time.Duration
	MinSpeechDuration  *time.Duration
}

// DefaultVADSourceOverrides returns the built-in per-source VAD slicing overrides.
func DefaultVADSourceOverrides() map[string]VADSourceOverride {
	return map[string]VADSourceOverride{
		"offline_bean": {
			MinGap:             new(DefaultOfflineBeanVADMinGap),
			MaxEpisodeDuration: new(DefaultOfflineBeanVADMaxEpisodeDuration),
			MinSpeechDuration:  new(DefaultOfflineBeanVADMinSpeechDuration),
		},
	}
}

// OptionalFloat represents an optional floating-point LLM parameter with three states:
//   - unset (Set == false): use default behavior or inherit from llm.*
//   - omitted (Set == true, Omit == true): explicitly omit from API requests
//   - explicit value (Set == true, Omit == false): send Value in API requests
type OptionalFloat struct {
	Set   bool
	Omit  bool
	Value float64
}

func (o OptionalFloat) FloatPtr() *float64 {
	if !o.Set || o.Omit {
		return nil
	}
	return new(o.Value)
}

// OptionalInt represents an optional integer LLM parameter with three states:
//   - unset (Set == false): omit by default or inherit from llm.*
//   - omitted (Set == true, Omit == true): explicitly omit from API requests
//   - explicit value (Set == true, Omit == false): send Value in API requests
type OptionalInt struct {
	Set   bool
	Omit  bool
	Value int
}

func (o OptionalInt) IntPtr() *int {
	if !o.Set || o.Omit {
		return nil
	}
	return new(o.Value)
}

type Config struct {
	ListenAddr        string
	DataDir           string
	Timezone          string
	InboxDir          string
	InboxPollInterval time.Duration
	AuthToken         string
	MaxUploadBytes    int64

	LocalInferURL       string
	LocalInferAPIKey    string
	LocalInferMaxWindow time.Duration

	ASRProvider               string
	ASRBaseURL                string
	ASRAPIKey                 string
	ASRModel                  string
	ASRLanguage               string
	ASRResponseFormat         string
	ASRTimeout                time.Duration
	ASRSeedAPIKey             string
	ASRSeedResourceID         string
	ASRSeedBaseURL            string
	ASRSeedTimeout            time.Duration
	EmbeddingProvider         string
	EmbeddingBaseURL          string
	EmbeddingAPIKey           string
	EmbeddingModel            string
	LLMProvider                   string
	LLMBaseURL                    string
	LLMAPIKey                     string
	LLMModel                      string
	LLMReasoningEffort            string
	LLMTemperature                OptionalFloat
	LLMTopP                       OptionalFloat
	LLMMaxCompletionTokens        *int
	LLMMaxTokens                  *int
	LLMSeed                       OptionalInt
	LLMTimeout                    time.Duration
	CorrectionEnabled             *bool
	CorrectionProvider            string
	CorrectionBaseURL             string
	CorrectionAPIKey              string
	CorrectionModel               string
	CorrectionReasoningEffort     string
	CorrectionTemperature         OptionalFloat
	CorrectionTopP                OptionalFloat
	CorrectionMaxCompletionTokens *int
	CorrectionMaxTokens           *int
	CorrectionSeed                OptionalInt
	CorrectionTimeout             *time.Duration
	CorrectionMaxWindowTokens     int
	CorrectionAudioGrounded       bool
	CorrectionAudioMode           string
	PipelineWorkers           int
	PipelineLeaseTTL          time.Duration
	PipelinePollInterval      time.Duration
	FFmpegBin                 string
	ShortEpisodeMaxDuration   time.Duration

	ONNXBin          string
	ONNXVADModel     string
	ONNXSpeakerModel string
	ONNXThreads      int

	VADMode                     string
	VADMinDuration              time.Duration
	VADSileroThreshold          float64
	VADMinGap                   time.Duration
	VADMaxEpisodeDuration       time.Duration
	VADMinSpeechDuration        time.Duration
	VADPadding                  time.Duration
	VADFFmpegNoiseDB            float64
	VADNearfieldFilterSources   []string
	VADNearfieldAbsDB           float64
	VADNearfieldSNRDB           float64
	VADNearfieldMinLoudDuration time.Duration
	VADNearfieldWindow          time.Duration
	VADNearfieldNoiseWindow     time.Duration
	VADSourceOverrides          map[string]VADSourceOverride

	PlaudEnabled            bool
	PlaudAPIBaseURL         string
	PlaudReadAPIBaseURL     string
	PlaudRefreshURL         string
	PlaudTokenFile          string
	PlaudClientID           string
	PlaudPollInterval       time.Duration
	AnkerLarkEnabled        bool
	AnkerLarkBin            string
	AnkerLarkProfile        string
	AnkerLarkOwnerIDs       string
	AnkerLarkFilterMode     string
	AnkerLarkPollInterval   time.Duration
	AnkerLarkCommandTimeout time.Duration

	VoiceprintMode                 string
	VoiceprintEndpoint             string
	VoiceprintModelID              string
	VoiceprintHighThreshold        float64
	VoiceprintLowThreshold         float64
	VoiceprintMargin               float64
	VoiceprintAutoBindSelf         bool
	VoiceprintMaxSamplesPerSpeaker int
	VoiceprintTimeout              time.Duration

	StoragePruneNoiseAfterDays      int
	StoragePruneDuplicatesAfterDays int
	StorageBackupDir                string
	StorageBackupIntervalHours      int
	StorageBackupKeepCount          int

	ConfigFile                    string
	ConfigFilePerm                os.FileMode
	ConfigFilePermissionsInsecure bool
	DataDirExplicit               bool

	// FieldSources records the cold-start source ("yaml" or "env_locked") of runtime-configurable
	// pipeline fields so Web/API settings can enforce env/CLI lock precedence and show field origins.
	FieldSources          map[string]string
	RawEmbeddingProvider  string
	RawEmbeddingBaseURL   string
	RawEmbeddingAPIKey    string
	RawCorrectionProvider string
	RawCorrectionBaseURL  string
	RawCorrectionAPIKey   string
	RawCorrectionModel    string
}

func (c *Config) setFieldSource(key, source string) {
	if c == nil || key == "" || source == "" {
		return
	}
	if c.FieldSources == nil {
		c.FieldSources = make(map[string]string)
	}
	c.FieldSources[key] = source
}

// FieldSource returns "env_locked", "yaml", or "default" for a runtime-configurable pipeline field.
func (c Config) FieldSource(key string) string {
	if c.FieldSources != nil {
		if src := c.FieldSources[key]; src != "" {
			return src
		}
	}
	return "default"
}

// IsFieldLocked reports whether key was set via environment variable or CLI flag.
func (c Config) IsFieldLocked(key string) bool {
	return c.FieldSource(key) == "env_locked"
}

func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "heard.db")
}

func (c Config) ArchiveDir() string {
	return filepath.Join(c.DataDir, "archive")
}

func (c Config) BackupDir() string {
	if d := strings.TrimSpace(c.StorageBackupDir); d != "" {
		return d
	}
	return filepath.Join(c.DataDir, "backups")
}

func (c Config) DefaultPlaudTokenFile() string {
	return filepath.Join(c.DataDir, "plaud-tokens.json")
}

func (c Config) LoopbackAuthTokenFile() string {
	return filepath.Join(c.DataDir, "auth_token")
}

func (c Config) Location() (*time.Location, error) {
	return LoadTimezone(c.Timezone)
}

func (c Config) ResolvedTimezone() string {
	if tz := strings.TrimSpace(c.Timezone); tz != "" {
		return tz
	}
	return time.Local.String()
}

func (c Config) LocalInferConfigured() bool {
	return strings.TrimSpace(c.LocalInferURL) != ""
}

func (c Config) NormalizedLocalInferURL() string {
	return NormalizeLocalInferRootURL(c.LocalInferURL)
}

func (c Config) EffectiveLocalInferMaxWindow() time.Duration {
	if c.LocalInferMaxWindow > 0 {
		return c.LocalInferMaxWindow
	}
	return DefaultLocalInferMaxWindow
}

func (c Config) EffectiveLocalInferASRTimeout() time.Duration {
	if c.ASRTimeout > 0 {
		return c.ASRTimeout
	}
	return DefaultLocalInferASRTimeout
}

func (c Config) hasCloudASRFields() bool {
	return strings.TrimSpace(c.ASRBaseURL) != "" ||
		strings.TrimSpace(c.ASRAPIKey) != "" ||
		strings.TrimSpace(c.ASRModel) != "" ||
		strings.TrimSpace(c.ASRSeedAPIKey) != "" ||
		strings.TrimSpace(c.ASRSeedBaseURL) != ""
}

// ShouldAutoDiscoverLocalInfer returns true when neither local_infer.url nor cloud ASR
// settings are configured and asr.provider was not explicitly disabled.
func (c Config) ShouldAutoDiscoverLocalInfer() bool {
	p := strings.ToLower(strings.TrimSpace(c.ASRProvider))
	if p == "disabled" || p == "openai_compat" || p == "deepgram" || p == "seed_asr" {
		return false
	}
	if c.LocalInferConfigured() {
		return false
	}
	return !c.hasCloudASRFields()
}

// EffectiveASRProvider resolves the active ASR backend from explicit override,
// top-level local_infer, or inferred cloud ASR credentials.
func (c Config) EffectiveASRProvider() string {
	p := strings.ToLower(strings.TrimSpace(c.ASRProvider))
	switch p {
	case "disabled", "openai_compat", "deepgram", "local_infer", "seed_asr":
		return p
	case "":
		if c.LocalInferConfigured() {
			return "local_infer"
		}
		if c.hasCloudASRFields() {
			if strings.TrimSpace(c.ASRSeedAPIKey) != "" || strings.TrimSpace(c.ASRSeedBaseURL) != "" {
				return "seed_asr"
			}
			if strings.Contains(strings.ToLower(c.ASRBaseURL), "deepgram") {
				return "deepgram"
			}
			return "openai_compat"
		}
		return ""
	default:
		return p
	}
}

func (c Config) EffectiveSeedASRAPIKey() string {
	return cmp.Or(strings.TrimSpace(c.ASRSeedAPIKey), strings.TrimSpace(c.ASRAPIKey))
}

func (c Config) EffectiveSeedASRBaseURL() string {
	return cmp.Or(strings.TrimSpace(c.ASRSeedBaseURL), DefaultSeedASRBaseURL)
}

func (c Config) EffectiveSeedASRResourceID() string {
	return cmp.Or(strings.TrimSpace(c.ASRSeedResourceID), DefaultSeedASRResourceID)
}

func (c Config) EffectiveSeedASRTimeout() time.Duration {
	if c.ASRSeedTimeout > 0 {
		return c.ASRSeedTimeout
	}
	return c.ASRTimeout
}

func (c Config) PipelineEnabled() bool {
	p := c.EffectiveASRProvider()
	return p != "" && p != "disabled"
}

func (c Config) VADEnabled() bool {
	return strings.ToLower(strings.TrimSpace(c.VADMode)) != "disabled"
}

// NormalizeSourceTypeList splits comma-separated items, trims whitespace, lowercases,
// drops empty tokens, and deduplicates while preserving order.
func NormalizeSourceTypeList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	var out []string
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		for part := range strings.SplitSeq(raw, ",") {
			norm := strings.ToLower(strings.TrimSpace(part))
			if norm == "" {
				continue
			}
			if _, ok := seen[norm]; ok {
				continue
			}
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out
}

// ShouldNearfieldFilter reports whether sourceType matches vad.nearfield_filter_sources
// (trimmed and case-insensitive).
func (c Config) ShouldNearfieldFilter(sourceType string) bool {
	target := strings.ToLower(strings.TrimSpace(sourceType))
	if target == "" {
		return false
	}
	for _, raw := range c.VADNearfieldFilterSources {
		for part := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(part), target) {
				return true
			}
		}
	}
	return false
}

// NormalizeCloudProvider normalizes an optional cloud LLM/Embedding provider name,
// defaulting empty strings to openai_compat for backward compatibility.
func NormalizeCloudProvider(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return DefaultCloudProvider
	}
	return p
}

// EffectiveProviderOriginURL resolves the canonical origin URL for a cloud provider,
// normalizing gemini with an empty base_url to AI Studio's default endpoint.
func EffectiveProviderOriginURL(providerName, baseURL string) string {
	if trimmed := strings.TrimSpace(baseURL); trimmed != "" {
		return trimmed
	}
	if NormalizeCloudProvider(providerName) == CloudProviderGemini {
		return DefaultGeminiBaseURL
	}
	return ""
}

func (c Config) EffectiveLLMProvider() string {
	return NormalizeCloudProvider(c.LLMProvider)
}

func (c Config) EffectiveEmbeddingProvider() string {
	if p := strings.ToLower(strings.TrimSpace(c.EmbeddingProvider)); p != "" {
		return p
	}
	return c.EffectiveLLMProvider()
}

func (c Config) EffectiveCorrectionProvider() string {
	if p := strings.ToLower(strings.TrimSpace(c.CorrectionProvider)); p != "" {
		return p
	}
	return c.EffectiveLLMProvider()
}

func (c Config) EmbeddingEnabled() bool {
	return strings.TrimSpace(c.EmbeddingBaseURL) != "" ||
		strings.TrimSpace(c.EmbeddingAPIKey) != "" ||
		strings.TrimSpace(c.EmbeddingModel) != ""
}

func (c Config) EffectiveEmbeddingBaseURL() string {
	if !c.EmbeddingEnabled() {
		return ""
	}
	if base := strings.TrimSpace(c.EmbeddingBaseURL); base != "" {
		return base
	}
	if c.EffectiveEmbeddingProvider() == c.EffectiveLLMProvider() {
		return strings.TrimSpace(c.LLMBaseURL)
	}
	return ""
}

func (c Config) EffectiveEmbeddingAPIKey() string {
	if !c.EmbeddingEnabled() {
		return ""
	}
	if key := strings.TrimSpace(c.EmbeddingAPIKey); key != "" {
		return key
	}
	embProv := c.EffectiveEmbeddingProvider()
	llmProv := c.EffectiveLLMProvider()
	if embProv != llmProv {
		return ""
	}
	embURL := strings.TrimSpace(c.EmbeddingBaseURL)
	if embURL == "" {
		return strings.TrimSpace(c.LLMAPIKey)
	}
	if sameURLOrigin(EffectiveProviderOriginURL(embProv, embURL), EffectiveProviderOriginURL(llmProv, c.LLMBaseURL)) {
		return strings.TrimSpace(c.LLMAPIKey)
	}
	return ""
}

func (c Config) LLMEnabled() bool {
	return strings.TrimSpace(c.LLMBaseURL) != "" ||
		strings.TrimSpace(c.LLMAPIKey) != "" ||
		strings.TrimSpace(c.LLMModel) != ""
}

func (c Config) hasExplicitCorrectionFields() bool {
	return strings.TrimSpace(c.CorrectionBaseURL) != "" ||
		strings.TrimSpace(c.CorrectionAPIKey) != "" ||
		strings.TrimSpace(c.CorrectionModel) != ""
}

func (c Config) CorrectionActive() bool {
	if c.CorrectionEnabled != nil {
		return *c.CorrectionEnabled
	}
	return c.LLMEnabled() || c.hasExplicitCorrectionFields()
}

func (c Config) EffectiveCorrectionBaseURL() string {
	if base := strings.TrimSpace(c.CorrectionBaseURL); base != "" {
		return base
	}
	if c.EffectiveCorrectionProvider() == c.EffectiveLLMProvider() {
		return strings.TrimSpace(c.LLMBaseURL)
	}
	return ""
}

func (c Config) EffectiveCorrectionAPIKey() string {
	if key := strings.TrimSpace(c.CorrectionAPIKey); key != "" {
		return key
	}
	corrProv := c.EffectiveCorrectionProvider()
	llmProv := c.EffectiveLLMProvider()
	if corrProv != llmProv {
		return ""
	}
	corrURL := strings.TrimSpace(c.CorrectionBaseURL)
	if corrURL == "" {
		return strings.TrimSpace(c.LLMAPIKey)
	}
	if sameURLOrigin(EffectiveProviderOriginURL(corrProv, corrURL), EffectiveProviderOriginURL(llmProv, c.LLMBaseURL)) {
		return strings.TrimSpace(c.LLMAPIKey)
	}
	return ""
}

func (c Config) EffectiveCorrectionModel() string {
	if model := strings.TrimSpace(c.CorrectionModel); model != "" {
		return model
	}
	if c.EffectiveCorrectionProvider() == c.EffectiveLLMProvider() {
		return strings.TrimSpace(c.LLMModel)
	}
	return ""
}

func normalizeReasoningEffortWire(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "omit" || v == "default" {
		return ""
	}
	return v
}

func (c Config) EffectiveLLMReasoningEffort() string {
	return normalizeReasoningEffortWire(c.LLMReasoningEffort)
}

func (c Config) EffectiveLLMTemperature() OptionalFloat {
	return c.LLMTemperature
}

func (c Config) EffectiveLLMTopP() OptionalFloat {
	return c.LLMTopP
}

func (c Config) EffectiveLLMMaxCompletionTokens() int {
	if c.LLMMaxCompletionTokens != nil {
		return *c.LLMMaxCompletionTokens
	}
	return 0
}

func (c Config) EffectiveLLMMaxTokens() int {
	if c.LLMMaxTokens != nil {
		return *c.LLMMaxTokens
	}
	return 0
}

func (c Config) EffectiveLLMSeed() OptionalInt {
	return c.LLMSeed
}

func (c Config) EffectiveLLMTimeout() time.Duration {
	return c.LLMTimeout
}

func (c Config) EffectiveCorrectionReasoningEffort() string {
	v := strings.ToLower(strings.TrimSpace(c.CorrectionReasoningEffort))
	if v == "omit" || v == "default" {
		return ""
	}
	if v != "" {
		return v
	}
	return c.EffectiveLLMReasoningEffort()
}

func (c Config) EffectiveCorrectionTemperature() OptionalFloat {
	if c.CorrectionTemperature.Set {
		return c.CorrectionTemperature
	}
	return c.LLMTemperature
}

func (c Config) EffectiveCorrectionTopP() OptionalFloat {
	if c.CorrectionTopP.Set {
		return c.CorrectionTopP
	}
	return c.LLMTopP
}

func (c Config) EffectiveCorrectionMaxCompletionTokens() int {
	if c.CorrectionMaxCompletionTokens != nil {
		return *c.CorrectionMaxCompletionTokens
	}
	if c.CorrectionMaxTokens != nil {
		return 0
	}
	return c.EffectiveLLMMaxCompletionTokens()
}

func (c Config) EffectiveCorrectionMaxTokens() int {
	if c.CorrectionMaxTokens != nil {
		return *c.CorrectionMaxTokens
	}
	if c.CorrectionMaxCompletionTokens != nil {
		return 0
	}
	return c.EffectiveLLMMaxTokens()
}

func (c Config) EffectiveCorrectionSeed() OptionalInt {
	if c.CorrectionSeed.Set {
		return c.CorrectionSeed
	}
	return c.LLMSeed
}

func (c Config) EffectiveCorrectionTimeout() time.Duration {
	if c.CorrectionTimeout != nil {
		return *c.CorrectionTimeout
	}
	return c.LLMTimeout
}

func (c Config) EffectiveCorrectionAudioMode() string {
	if strings.EqualFold(strings.TrimSpace(c.CorrectionAudioMode), "manual") {
		return "manual"
	}
	return DefaultCorrectionAudioMode
}

// ResolveONNX resolves explicit onnx.* settings or probes conventional installation paths
// (such as the unified Dockerfile's /opt/heard-onnx-helper and /models or <data-dir>/models).
func (c Config) ResolveONNX() ResolvedONNX {
	return resolveONNXWithProbes(c, defaultONNXBinCandidates, []string{"/models", filepath.Join(c.DataDir, "models")}, exec.LookPath)
}

func resolveONNXWithProbes(
	c Config,
	binCandidates []string,
	modelDirs []string,
	lookPath func(string) (string, error),
) ResolvedONNX {
	threads := c.ONNXThreads
	if threads <= 0 {
		threads = DefaultONNXThreads
	}
	out := ResolvedONNX{
		Bin:          strings.TrimSpace(c.ONNXBin),
		VADModel:     strings.TrimSpace(c.ONNXVADModel),
		SpeakerModel: strings.TrimSpace(c.ONNXSpeakerModel),
		Threads:      threads,
	}

	if out.Bin == "" {
		for _, cand := range binCandidates {
			if isRegularExecutableOrFile(cand) {
				out.Bin = cand
				break
			}
		}
		if out.Bin == "" && lookPath != nil {
			if found, err := lookPath("heard-onnx-helper"); err == nil && strings.TrimSpace(found) != "" {
				out.Bin = found
			}
		}
	}

	if out.VADModel == "" {
		for _, dir := range modelDirs {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			cand := filepath.Join(dir, "silero_vad.onnx")
			if isNonEmptyRegularFile(cand) {
				out.VADModel = cand
				break
			}
		}
	}

	if out.SpeakerModel == "" {
		for _, dir := range modelDirs {
			if strings.TrimSpace(dir) == "" {
				continue
			}
			for _, name := range defaultSpeakerModelNames {
				cand := filepath.Join(dir, name)
				if isNonEmptyRegularFile(cand) {
					out.SpeakerModel = cand
					break
				}
			}
			if out.SpeakerModel != "" {
				break
			}
			if found := findFallbackSpeakerONNX(dir); found != "" {
				out.SpeakerModel = found
				break
			}
		}
	}

	return out
}

func isRegularExecutableOrFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isNonEmptyRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

func findFallbackSpeakerONNX(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		lower := strings.ToLower(name)
		if !strings.HasSuffix(lower, ".onnx") || strings.Contains(lower, "silero") || strings.Contains(lower, "vad") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cand := filepath.Join(dir, name)
		if isNonEmptyRegularFile(cand) {
			return cand
		}
	}
	return ""
}

// EffectiveVoiceprintMode determines the active voiceprint mode from explicit config or local ONNX paths.
func (c Config) EffectiveVoiceprintMode(onnx ResolvedONNX) string {
	mode := strings.ToLower(strings.TrimSpace(c.VoiceprintMode))
	switch mode {
	case "disabled":
		return "disabled"
	case "cli":
		return "cli"
	case "http":
		return "http"
	case "", "auto":
		if strings.TrimSpace(c.VoiceprintEndpoint) != "" {
			return "http"
		}
		if onnx.Bin != "" && onnx.SpeakerModel != "" && onnx.VADModel != "" {
			return "cli"
		}
		return "disabled"
	default:
		return mode
	}
}

func NormalizeVoiceprintModelID(raw string) string {
	id := strings.TrimSpace(raw)
	switch id {
	case "cnceleb_resnet34_LM", "wespeaker-cnceleb-resnet34-lm":
		return DefaultVoiceprintModelID
	default:
		return id
	}
}

func DeriveVoiceprintModelID(explicitModelID, remoteModelID, speakerModelPath string) string {
	if id := NormalizeVoiceprintModelID(explicitModelID); id != "" {
		return id
	}
	if id := strings.TrimSpace(remoteModelID); id != "" {
		return id
	}
	p := strings.TrimSpace(speakerModelPath)
	if p == "" {
		return ""
	}
	base := filepath.Base(p)
	if strings.EqualFold(base, "cnceleb_resnet34_LM.onnx") {
		return DefaultVoiceprintModelID
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	return strings.TrimSpace(stem)
}

func NormalizeLocalInferRootURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	if lower := strings.ToLower(trimmed); strings.HasSuffix(lower, "/v1") {
		trimmed = strings.TrimRight(trimmed[:len(trimmed)-3], "/")
	}
	return trimmed
}

func IsLoopbackListenAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

const maxAuthTokenFileBytes = 4096

func readVerifiedTokenFile(tokenPath string) (string, error) {
	f, err := openTokenFileNoFollow(tokenPath, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat auth token file %q: %w", tokenPath, err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("auth token path %q must be a regular file", tokenPath)
	}
	if err := enforceTokenFileMode(f, fi); err != nil {
		return "", fmt.Errorf("enforce 0600 permissions on auth token file %q: %w", tokenPath, err)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxAuthTokenFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read auth token file %q: %w", tokenPath, err)
	}
	if len(raw) > maxAuthTokenFileBytes {
		return "", fmt.Errorf("auth token file %q exceeds %d bytes", tokenPath, maxAuthTokenFileBytes)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("auth token file %q is empty", tokenPath)
	}
	return token, nil
}

func createTempTokenFile(dataDir string) (*os.File, error) {
	var suffix [12]byte
	for range 16 {
		if _, err := rand.Read(suffix[:]); err != nil {
			return nil, fmt.Errorf("generate temp auth token filename: %w", err)
		}
		tmpPath := filepath.Join(dataDir, ".auth_token-"+hex.EncodeToString(suffix[:]))
		f, err := openTokenFileNoFollow(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
		if err == nil {
			return f, nil
		}
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return nil, err
	}
	return nil, errors.New("could not allocate unique temp auth token file")
}

// EnsureLoopbackAuthToken loads or atomically creates a cryptographically random 0600 Bearer token
// at <data-dir>/auth_token for loopback zero-config launches. Concurrent callers converge on the
// single winning token without overwriting each other, and symlinks are rejected without following.
func EnsureLoopbackAuthToken(dataDir string) (token string, tokenPath string, created bool, err error) {
	if strings.TrimSpace(dataDir) == "" {
		return "", "", false, errors.New("data directory must not be empty")
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", "", false, fmt.Errorf("create data directory %q: %w", dataDir, err)
	}
	tokenPath = filepath.Join(dataDir, "auth_token")

	if existing, readErr := readVerifiedTokenFile(tokenPath); readErr == nil {
		return existing, tokenPath, false, nil
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", "", false, readErr
	}

	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", false, fmt.Errorf("generate random auth token: %w", err)
	}
	token = hex.EncodeToString(buf[:])

	tmpFile, err := createTempTokenFile(dataDir)
	if err != nil {
		return "", "", false, fmt.Errorf("create temp auth token file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	tmpFI, err := tmpFile.Stat()
	if err != nil {
		_ = tmpFile.Close()
		return "", "", false, fmt.Errorf("stat temp auth token file: %w", err)
	}
	if err := enforceTokenFileMode(tmpFile, tmpFI); err != nil {
		_ = tmpFile.Close()
		return "", "", false, fmt.Errorf("enforce permissions on temp auth token file: %w", err)
	}
	if _, err := tmpFile.WriteString(token + "\n"); err != nil {
		_ = tmpFile.Close()
		return "", "", false, fmt.Errorf("write auth token file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", "", false, fmt.Errorf("sync auth token file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", "", false, fmt.Errorf("close auth token file: %w", err)
	}

	if pubErr := publishTokenFileFn(tmpPath, tokenPath); pubErr == nil {
		return token, tokenPath, true, nil
	} else if errors.Is(pubErr, os.ErrExist) {
		winner, readErr := readVerifiedTokenFile(tokenPath)
		if readErr != nil {
			return "", "", false, readErr
		}
		return winner, tokenPath, false, nil
	} else {
		return "", "", false, fmt.Errorf("publish auth token file %q: %w", tokenPath, pubErr)
	}
}

var publishTokenFileFn = publishTokenFile

// UserLoopbackDataDir returns the platform user-level discovery directory matching
// apps/recorder's default_local_server_data_dir() so zero-config loopback launches can
// discover the auto-generated auth_token across different working directories.
func UserLoopbackDataDir(lookupEnv func(string) (string, bool)) (string, bool) {
	return userLoopbackDataDirForOS(runtime.GOOS, lookupEnv)
}

func userLoopbackDataDirForOS(goos string, lookupEnv func(string) (string, bool)) (string, bool) {
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	switch goos {
	case "darwin":
		if home, ok := lookupNonEmptyEnv(lookupEnv, "HOME"); ok {
			return filepath.Join(home, "Library", "Application Support", "heard"), true
		}
		return "", false
	case "windows":
		for _, key := range []string{"APPDATA", "LOCALAPPDATA"} {
			if val, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
				return filepath.Join(val, "heard"), true
			}
		}
		if profile, ok := lookupNonEmptyEnv(lookupEnv, "USERPROFILE"); ok {
			return filepath.Join(profile, "AppData", "Roaming", "heard"), true
		}
		return "", false
	default:
		if home, ok := lookupNonEmptyEnv(lookupEnv, "HOME"); ok {
			return filepath.Join(home, ".local", "share", "heard"), true
		}
		return "", false
	}
}

func sameDirectory(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	fiA, errA := os.Stat(a)
	fiB, errB := os.Stat(b)
	if errA == nil && errB == nil && os.SameFile(fiA, fiB) {
		return true
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && filepath.Clean(absA) == filepath.Clean(absB)
}

// MirrorLoopbackAuthToken atomically mirrors an already-validated loopback auth token into
// mirrorDir/auth_token with 0600 (Unix) / owner-only protected DACL (Windows) permissions.
// Symlinks, FIFOs, and non-regular files at mirrorDir or mirrorDir/auth_token are rejected
// without blocking or following. If primaryDataDir resolves to mirrorDir, it is a no-op.
func MirrorLoopbackAuthToken(token, primaryDataDir, mirrorDir string) (mirrorPath string, mirrored bool, err error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false, errors.New("auth token must not be empty")
	}
	if strings.TrimSpace(mirrorDir) == "" {
		return "", false, errors.New("mirror directory must not be empty")
	}
	if sameDirectory(primaryDataDir, mirrorDir) {
		return filepath.Join(mirrorDir, "auth_token"), false, nil
	}

	if err := os.MkdirAll(mirrorDir, 0o700); err != nil {
		return "", false, fmt.Errorf("create user discovery directory %q: %w", mirrorDir, err)
	}
	dirInfo, err := os.Lstat(mirrorDir)
	if err != nil {
		return "", false, fmt.Errorf("stat user discovery directory %q: %w", mirrorDir, err)
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return "", false, fmt.Errorf("user discovery directory %q must be a real directory, not a symlink", mirrorDir)
	}

	mirrorPath = filepath.Join(mirrorDir, "auth_token")
	if lfi, lstatErr := os.Lstat(mirrorPath); lstatErr == nil {
		if lfi.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("auth token mirror path %q must not be a symlink", mirrorPath)
		}
		if !lfi.Mode().IsRegular() {
			return "", false, fmt.Errorf("auth token mirror path %q must be a regular file", mirrorPath)
		}
		if existing, readErr := readVerifiedTokenFile(mirrorPath); readErr == nil && existing == token {
			return mirrorPath, false, nil
		} else if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			if !strings.Contains(readErr.Error(), "is empty") && !strings.Contains(readErr.Error(), "exceeds") {
				return "", false, readErr
			}
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return "", false, fmt.Errorf("stat auth token mirror path %q: %w", mirrorPath, lstatErr)
	}

	tmpFile, err := createTempTokenFile(mirrorDir)
	if err != nil {
		return "", false, fmt.Errorf("create temp mirror auth token file: %w", err)
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()

	tmpFI, err := tmpFile.Stat()
	if err != nil {
		_ = tmpFile.Close()
		return "", false, fmt.Errorf("stat temp mirror auth token file: %w", err)
	}
	if err := enforceTokenFileMode(tmpFile, tmpFI); err != nil {
		_ = tmpFile.Close()
		return "", false, fmt.Errorf("enforce permissions on temp mirror auth token file: %w", err)
	}
	if _, err := tmpFile.WriteString(token + "\n"); err != nil {
		_ = tmpFile.Close()
		return "", false, fmt.Errorf("write mirror auth token file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return "", false, fmt.Errorf("sync mirror auth token file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return "", false, fmt.Errorf("close mirror auth token file: %w", err)
	}

	if err := replaceTokenFile(tmpPath, mirrorPath); err != nil {
		return "", false, fmt.Errorf("publish mirror auth token file %q: %w", mirrorPath, err)
	}
	return mirrorPath, true, nil
}

func LoadTimezone(raw string) (*time.Location, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "Local") {
		return time.Local, nil
	}
	if strings.EqualFold(trimmed, "UTC") || strings.EqualFold(trimmed, "Z") {
		return time.UTC, nil
	}
	if len(trimmed) == 6 && (trimmed[0] == '+' || trimmed[0] == '-') && trimmed[3] == ':' {
		hh, errH := strconv.Atoi(trimmed[1:3])
		mm, errM := strconv.Atoi(trimmed[4:6])
		if errH != nil || errM != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
			return nil, fmt.Errorf("invalid server.timezone %q (expected IANA name or ±HH:MM)", raw)
		}
		sign := 1
		if trimmed[0] == '-' {
			sign = -1
		}
		return time.FixedZone(trimmed, sign*(hh*3600+mm*60)), nil
	}
	loc, err := time.LoadLocation(trimmed)
	if err != nil {
		return nil, fmt.Errorf("invalid server.timezone %q: %w", raw, err)
	}
	return loc, nil
}

// ValidateBootstrap validates the minimal server settings required before opening
// SQLite and merging persisted runtime_settings overrides.
func (c Config) ValidateBootstrap() error {
	var errs []error
	if strings.TrimSpace(c.ListenAddr) == "" {
		errs = append(errs, errors.New("listen address must not be empty"))
	}
	if strings.TrimSpace(c.DataDir) == "" {
		errs = append(errs, errors.New("data directory must not be empty"))
	}
	if _, err := LoadTimezone(c.Timezone); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(c.InboxDir) == "" {
		errs = append(errs, errors.New("inbox directory must not be empty"))
	}
	if c.InboxPollInterval <= 0 {
		errs = append(errs, errors.New("inbox poll interval must be positive"))
	}
	if strings.TrimSpace(c.AuthToken) == "" && !IsLoopbackListenAddr(c.ListenAddr) {
		errs = append(errs, errors.New("HEARD_AUTH_TOKEN (or --auth-token or server.auth_token in config.yaml) is required when listening on a non-loopback address"))
	}
	if c.MaxUploadBytes <= 0 {
		errs = append(errs, errors.New("max upload bytes must be positive"))
	}
	return errors.Join(errs...)
}

func (c Config) Validate() error {
	var errs []error
	if err := c.ValidateBootstrap(); err != nil {
		errs = append(errs, err)
	}

	if strings.TrimSpace(c.LocalInferURL) != "" {
		if err := validateHTTPURL("HEARD_LOCAL_INFER_URL", c.LocalInferURL); err != nil {
			errs = append(errs, err)
		}
	}
	if c.LocalInferMaxWindow < 0 {
		errs = append(errs, errors.New("HEARD_LOCAL_INFER_MAX_WINDOW must be >= 0"))
	}

	asrProvider := strings.ToLower(strings.TrimSpace(c.ASRProvider))
	switch asrProvider {
	case "", "disabled", "local_infer", "openai_compat", "deepgram", "seed_asr":
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_ASR_PROVIDER %q (expected disabled, local_infer, openai_compat, deepgram, or seed_asr)", c.ASRProvider))
	}

	effASR := c.EffectiveASRProvider()
	switch effASR {
	case "openai_compat", "deepgram":
		if err := validateHTTPURL("HEARD_ASR_BASE_URL", c.ASRBaseURL); err != nil {
			errs = append(errs, err)
		}
		if strings.TrimSpace(c.ASRAPIKey) == "" {
			errs = append(errs, errors.New("HEARD_ASR_API_KEY is required when cloud ASR is configured"))
		}
		if strings.TrimSpace(c.ASRModel) == "" {
			errs = append(errs, errors.New("HEARD_ASR_MODEL is required when cloud ASR is configured"))
		}
	case "seed_asr":
		if c.EffectiveSeedASRAPIKey() == "" {
			errs = append(errs, errors.New("HEARD_ASR_SEED_API_KEY is required when seed_asr is configured"))
		}
		if strings.TrimSpace(c.ASRSeedBaseURL) != "" {
			if err := validateHTTPURL("HEARD_ASR_SEED_BASE_URL", c.ASRSeedBaseURL); err != nil {
				errs = append(errs, err)
			}
		}
	}

	switch strings.ToLower(strings.TrimSpace(c.ASRResponseFormat)) {
	case "", "verbose_json", "diarized_json", "json":
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_ASR_RESPONSE_FORMAT %q (expected verbose_json, diarized_json, or json)", c.ASRResponseFormat))
	}
	if c.ASRTimeout < 0 {
		errs = append(errs, errors.New("HEARD_ASR_TIMEOUT must be >= 0"))
	}
	if c.ASRSeedTimeout < 0 {
		errs = append(errs, errors.New("HEARD_ASR_SEED_TIMEOUT must be >= 0"))
	}

	if err := validateCloudProvider("HEARD_EMBEDDING_PROVIDER", c.EmbeddingProvider); err != nil {
		errs = append(errs, err)
	}
	if err := validateCloudProvider("HEARD_LLM_PROVIDER", c.LLMProvider); err != nil {
		errs = append(errs, err)
	}
	if err := validateCloudProvider("HEARD_CORRECTION_PROVIDER", c.CorrectionProvider); err != nil {
		errs = append(errs, err)
	}

	if c.EmbeddingEnabled() {
		effEmbProv := c.EffectiveEmbeddingProvider()
		effEmbBase := c.EffectiveEmbeddingBaseURL()
		if effEmbProv == CloudProviderGemini {
			if effEmbBase != "" {
				if err := validateHTTPURL("HEARD_EMBEDDING_BASE_URL", effEmbBase); err != nil {
					errs = append(errs, err)
				}
			}
		} else {
			if err := validateHTTPURL("HEARD_EMBEDDING_BASE_URL", effEmbBase); err != nil {
				errs = append(errs, err)
			}
		}
		if c.EffectiveEmbeddingAPIKey() == "" {
			errs = append(errs, errors.New("HEARD_EMBEDDING_API_KEY (or HEARD_LLM_API_KEY) is required when embedding provider is configured"))
		}
		if strings.TrimSpace(c.EmbeddingModel) == "" {
			errs = append(errs, errors.New("HEARD_EMBEDDING_MODEL is required when embedding provider is configured"))
		}
	}

	if c.LLMEnabled() {
		effLLMProv := c.EffectiveLLMProvider()
		if effLLMProv == CloudProviderGemini {
			if strings.TrimSpace(c.LLMBaseURL) != "" {
				if err := validateHTTPURL("HEARD_LLM_BASE_URL", c.LLMBaseURL); err != nil {
					errs = append(errs, err)
				}
			}
		} else {
			if err := validateHTTPURL("HEARD_LLM_BASE_URL", c.LLMBaseURL); err != nil {
				errs = append(errs, err)
			}
		}
		if strings.TrimSpace(c.LLMAPIKey) == "" {
			errs = append(errs, errors.New("HEARD_LLM_API_KEY is required when LLM provider is configured"))
		}
		if strings.TrimSpace(c.LLMModel) == "" {
			errs = append(errs, errors.New("HEARD_LLM_MODEL is required when LLM provider is configured"))
		}
	}
	if err := validateReasoningEffort("HEARD_LLM_REASONING_EFFORT", c.LLMReasoningEffort); err != nil {
		errs = append(errs, err)
	}
	if err := validateOptionalFloatRange("HEARD_LLM_TEMPERATURE", c.LLMTemperature, 0, 2); err != nil {
		errs = append(errs, err)
	}
	if err := validateOptionalFloatRange("HEARD_LLM_TOP_P", c.LLMTopP, 0, 1); err != nil {
		errs = append(errs, err)
	}
	if c.LLMMaxCompletionTokens != nil && *c.LLMMaxCompletionTokens < 0 {
		errs = append(errs, errors.New("HEARD_LLM_MAX_COMPLETION_TOKENS must be >= 0"))
	}
	if c.LLMMaxTokens != nil && *c.LLMMaxTokens < 0 {
		errs = append(errs, errors.New("HEARD_LLM_MAX_TOKENS must be >= 0"))
	}
	if c.EffectiveLLMMaxCompletionTokens() > 0 && c.EffectiveLLMMaxTokens() > 0 {
		errs = append(errs, errors.New("HEARD_LLM_MAX_COMPLETION_TOKENS and HEARD_LLM_MAX_TOKENS cannot both be > 0"))
	}
	if c.LLMTimeout < 0 {
		errs = append(errs, errors.New("HEARD_LLM_TIMEOUT must be >= 0"))
	}

	if c.CorrectionActive() {
		effCorrProv := c.EffectiveCorrectionProvider()
		effCorrBase := c.EffectiveCorrectionBaseURL()
		if effCorrProv == CloudProviderGemini {
			if effCorrBase != "" {
				if err := validateHTTPURL("HEARD_LLM_CORRECT_BASE_URL", effCorrBase); err != nil {
					errs = append(errs, err)
				}
			}
		} else {
			if err := validateHTTPURL("HEARD_LLM_CORRECT_BASE_URL", effCorrBase); err != nil {
				errs = append(errs, err)
			}
		}
		if c.EffectiveCorrectionAPIKey() == "" {
			errs = append(errs, errors.New("HEARD_LLM_CORRECT_API_KEY (or HEARD_LLM_API_KEY) is required when correction is enabled"))
		}
		if c.EffectiveCorrectionModel() == "" {
			errs = append(errs, errors.New("HEARD_LLM_CORRECT_MODEL (or HEARD_LLM_MODEL) is required when correction is enabled"))
		}
	}
	if err := validateReasoningEffort("HEARD_LLM_CORRECT_REASONING_EFFORT", c.CorrectionReasoningEffort); err != nil {
		errs = append(errs, err)
	}
	if err := validateOptionalFloatRange("HEARD_LLM_CORRECT_TEMPERATURE", c.CorrectionTemperature, 0, 2); err != nil {
		errs = append(errs, err)
	}
	if err := validateOptionalFloatRange("HEARD_LLM_CORRECT_TOP_P", c.CorrectionTopP, 0, 1); err != nil {
		errs = append(errs, err)
	}
	if c.CorrectionMaxCompletionTokens != nil && *c.CorrectionMaxCompletionTokens < 0 {
		errs = append(errs, errors.New("HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS must be >= 0"))
	}
	if c.CorrectionMaxTokens != nil && *c.CorrectionMaxTokens < 0 {
		errs = append(errs, errors.New("HEARD_LLM_CORRECT_MAX_TOKENS must be >= 0"))
	}
	if c.CorrectionMaxCompletionTokens != nil && *c.CorrectionMaxCompletionTokens > 0 && c.CorrectionMaxTokens != nil && *c.CorrectionMaxTokens > 0 {
		errs = append(errs, errors.New("HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS and HEARD_LLM_CORRECT_MAX_TOKENS cannot both be > 0"))
	}
	if c.CorrectionTimeout != nil && *c.CorrectionTimeout < 0 {
		errs = append(errs, errors.New("HEARD_LLM_CORRECT_TIMEOUT must be >= 0"))
	}

	if c.CorrectionMaxWindowTokens <= 0 {
		errs = append(errs, errors.New("HEARD_CORRECTION_MAX_WINDOW_TOKENS must be positive"))
	}
	switch strings.ToLower(strings.TrimSpace(c.CorrectionAudioMode)) {
	case "", "auto", "manual":
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_CORRECTION_AUDIO_MODE %q (expected auto or manual)", c.CorrectionAudioMode))
	}

	if c.PipelineWorkers <= 0 {
		errs = append(errs, errors.New("HEARD_PIPELINE_WORKERS must be positive"))
	}
	if c.PipelineLeaseTTL < MinPipelineLeaseTTL {
		errs = append(errs, fmt.Errorf("HEARD_PIPELINE_LEASE_TTL must be at least %s", MinPipelineLeaseTTL))
	}
	if c.PipelinePollInterval <= 0 {
		errs = append(errs, errors.New("HEARD_PIPELINE_POLL_INTERVAL must be positive"))
	}
	if strings.TrimSpace(c.FFmpegBin) == "" {
		errs = append(errs, errors.New("HEARD_FFMPEG_BIN must not be empty"))
	}
	if c.ShortEpisodeMaxDuration < 0 {
		errs = append(errs, errors.New("HEARD_SHORT_EPISODE_MAX_DURATION must be >= 0"))
	}

	if c.ONNXThreads <= 0 {
		errs = append(errs, errors.New("HEARD_ONNX_THREADS must be positive"))
	}

	resolvedONNX := c.ResolveONNX()
	vadMode := strings.ToLower(strings.TrimSpace(c.VADMode))
	switch vadMode {
	case "auto", "ffmpeg", "disabled":
	case "silero":
		if resolvedONNX.Bin == "" {
			errs = append(errs, errors.New("HEARD_ONNX_BIN (or installed heard-onnx-helper) is required when HEARD_VAD_MODE is silero"))
		}
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_VAD_MODE %q (expected auto, silero, ffmpeg, or disabled)", c.VADMode))
	}
	if c.VADMinDuration <= 0 {
		errs = append(errs, errors.New("HEARD_VAD_MIN_DURATION must be positive"))
	}
	if math.IsNaN(c.VADSileroThreshold) || math.IsInf(c.VADSileroThreshold, 0) || c.VADSileroThreshold <= 0 || c.VADSileroThreshold >= 1 {
		errs = append(errs, errors.New("HEARD_VAD_SILERO_THRESHOLD must be strictly between 0 and 1"))
	}
	if c.VADMinGap <= 0 {
		errs = append(errs, errors.New("HEARD_VAD_MIN_GAP must be positive"))
	}
	if c.VADMaxEpisodeDuration <= 0 {
		errs = append(errs, errors.New("HEARD_VAD_MAX_EPISODE_DURATION must be positive"))
	}
	if c.VADMinSpeechDuration < 0 {
		errs = append(errs, errors.New("HEARD_VAD_MIN_SPEECH_DURATION must be >= 0"))
	}
	if c.VADPadding < 0 {
		errs = append(errs, errors.New("HEARD_VAD_PADDING must be >= 0"))
	}
	if math.IsNaN(c.VADFFmpegNoiseDB) || math.IsInf(c.VADFFmpegNoiseDB, 0) || c.VADFFmpegNoiseDB < -90 || c.VADFFmpegNoiseDB > -5 {
		errs = append(errs, errors.New("HEARD_VAD_FFMPEG_NOISE_DB must be between -90 and -5"))
	}
	if math.IsNaN(c.VADNearfieldAbsDB) || math.IsInf(c.VADNearfieldAbsDB, 0) || c.VADNearfieldAbsDB < -90 || c.VADNearfieldAbsDB > 0 {
		errs = append(errs, errors.New("HEARD_VAD_NEARFIELD_ABS_DB must be between -90 and 0"))
	}
	if math.IsNaN(c.VADNearfieldSNRDB) || math.IsInf(c.VADNearfieldSNRDB, 0) || c.VADNearfieldSNRDB < 0 || c.VADNearfieldSNRDB > 60 {
		errs = append(errs, errors.New("HEARD_VAD_NEARFIELD_SNR_DB must be between 0 and 60"))
	}
	if c.VADNearfieldMinLoudDuration < 0 || c.VADNearfieldMinLoudDuration > 30*time.Second {
		errs = append(errs, errors.New("HEARD_VAD_NEARFIELD_MIN_LOUD_DURATION must be between 0s and 30s"))
	}
	if c.VADNearfieldWindow < 0 || c.VADNearfieldWindow > 5*time.Minute {
		errs = append(errs, errors.New("HEARD_VAD_NEARFIELD_WINDOW must be between 0s and 5m"))
	}
	if c.VADNearfieldNoiseWindow < 5*time.Second || c.VADNearfieldNoiseWindow > 10*time.Minute {
		errs = append(errs, errors.New("HEARD_VAD_NEARFIELD_NOISE_WINDOW must be between 5s and 10m"))
	}
	for src, ov := range c.VADSourceOverrides {
		norm := strings.ToLower(strings.TrimSpace(src))
		if norm == "" {
			errs = append(errs, errors.New("vad.source_overrides key must not be empty"))
			continue
		}
		if ov.MinGap != nil && *ov.MinGap <= 0 {
			errs = append(errs, fmt.Errorf("vad.source_overrides.%s.min_gap must be positive", norm))
		}
		if ov.MaxEpisodeDuration != nil && *ov.MaxEpisodeDuration <= 0 {
			errs = append(errs, fmt.Errorf("vad.source_overrides.%s.max_episode_duration must be positive", norm))
		}
		if ov.MinSpeechDuration != nil && *ov.MinSpeechDuration < 0 {
			errs = append(errs, fmt.Errorf("vad.source_overrides.%s.min_speech_duration must be >= 0", norm))
		}
	}

	if c.PlaudPollInterval <= 0 {
		errs = append(errs, errors.New("HEARD_PLAUD_POLL_INTERVAL must be positive"))
	}
	if c.PlaudEnabled {
		if err := validatePlaudConfigURL("HEARD_PLAUD_API_BASE", c.PlaudAPIBaseURL); err != nil {
			errs = append(errs, err)
		}
		if strings.TrimSpace(c.PlaudReadAPIBaseURL) != "" {
			if err := validatePlaudConfigURL("HEARD_PLAUD_READ_API_BASE", c.PlaudReadAPIBaseURL); err != nil {
				errs = append(errs, err)
			}
		}
		if strings.TrimSpace(c.PlaudRefreshURL) != "" {
			if err := validatePlaudConfigURL("HEARD_PLAUD_REFRESH_URL", c.PlaudRefreshURL); err != nil {
				errs = append(errs, err)
			}
		}
		if strings.TrimSpace(c.PlaudTokenFile) == "" {
			errs = append(errs, errors.New("HEARD_PLAUD_TOKEN_FILE must not be empty when HEARD_PLAUD_ENABLED is true"))
		}
	}

	if strings.TrimSpace(c.AnkerLarkBin) == "" {
		errs = append(errs, errors.New("HEARD_ANKER_LARK_BIN must not be empty"))
	}
	if strings.TrimSpace(c.AnkerLarkOwnerIDs) == "" {
		errs = append(errs, errors.New("HEARD_ANKER_LARK_OWNER_IDS must not be empty"))
	}
	switch strings.ToLower(strings.TrimSpace(c.AnkerLarkFilterMode)) {
	case "anker", "audio_only", "all":
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_ANKER_LARK_FILTER_MODE %q (expected anker, audio_only, or all)", c.AnkerLarkFilterMode))
	}
	if c.AnkerLarkPollInterval <= 0 {
		errs = append(errs, errors.New("HEARD_ANKER_LARK_POLL_INTERVAL must be positive"))
	}
	if c.AnkerLarkCommandTimeout <= 0 {
		errs = append(errs, errors.New("HEARD_ANKER_LARK_COMMAND_TIMEOUT must be positive"))
	}

	vpMode := strings.ToLower(strings.TrimSpace(c.VoiceprintMode))
	switch vpMode {
	case "", "auto", "disabled", "cli", "http":
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_VOICEPRINT_MODE %q (expected auto, disabled, cli, or http)", c.VoiceprintMode))
	}
	if math.IsNaN(c.VoiceprintHighThreshold) || math.IsInf(c.VoiceprintHighThreshold, 0) || c.VoiceprintHighThreshold <= 0 || c.VoiceprintHighThreshold > 1 {
		errs = append(errs, errors.New("HEARD_VOICEPRINT_HIGH_THRESHOLD must be in (0, 1]"))
	}
	if math.IsNaN(c.VoiceprintLowThreshold) || math.IsInf(c.VoiceprintLowThreshold, 0) || c.VoiceprintLowThreshold <= 0 || c.VoiceprintLowThreshold >= c.VoiceprintHighThreshold {
		errs = append(errs, errors.New("HEARD_VOICEPRINT_LOW_THRESHOLD must be > 0 and < HEARD_VOICEPRINT_HIGH_THRESHOLD"))
	}
	if math.IsNaN(c.VoiceprintMargin) || math.IsInf(c.VoiceprintMargin, 0) || c.VoiceprintMargin < 0 || c.VoiceprintMargin >= 1 {
		errs = append(errs, errors.New("HEARD_VOICEPRINT_MARGIN must be in [0, 1)"))
	}
	if c.VoiceprintMaxSamplesPerSpeaker <= 0 {
		errs = append(errs, errors.New("HEARD_VOICEPRINT_MAX_SAMPLES_PER_SPEAKER must be positive"))
	}
	if c.VoiceprintTimeout <= 0 {
		errs = append(errs, errors.New("HEARD_VOICEPRINT_TIMEOUT must be positive"))
	}
	switch vpMode {
	case "cli":
		if resolvedONNX.Bin == "" {
			errs = append(errs, errors.New("HEARD_ONNX_BIN (or installed heard-onnx-helper) is required when voiceprint mode is cli"))
		}
		if resolvedONNX.SpeakerModel == "" {
			errs = append(errs, errors.New("HEARD_ONNX_SPEAKER_MODEL (or speaker model under /models) is required when voiceprint mode is cli"))
		}
		if resolvedONNX.VADModel == "" {
			errs = append(errs, errors.New("HEARD_ONNX_VAD_MODEL (or silero_vad.onnx under /models) is required when voiceprint mode is cli"))
		}
	case "http":
		if err := validateHTTPURL("HEARD_VOICEPRINT_ENDPOINT", c.VoiceprintEndpoint); err != nil {
			errs = append(errs, err)
		}
	case "", "auto":
		if strings.TrimSpace(c.VoiceprintEndpoint) != "" {
			if err := validateHTTPURL("HEARD_VOICEPRINT_ENDPOINT", c.VoiceprintEndpoint); err != nil {
				errs = append(errs, err)
			}
		}
	}

	const maxStorageRetentionDays = 36500
	if c.StoragePruneNoiseAfterDays < 0 || c.StoragePruneNoiseAfterDays > maxStorageRetentionDays {
		errs = append(errs, fmt.Errorf("HEARD_STORAGE_PRUNE_NOISE_AFTER_DAYS must be between 0 and %d", maxStorageRetentionDays))
	}
	if c.StoragePruneDuplicatesAfterDays < 0 || c.StoragePruneDuplicatesAfterDays > maxStorageRetentionDays {
		errs = append(errs, fmt.Errorf("HEARD_STORAGE_PRUNE_DUPLICATES_AFTER_DAYS must be between 0 and %d", maxStorageRetentionDays))
	}
	if c.StorageBackupIntervalHours < 0 {
		errs = append(errs, errors.New("HEARD_STORAGE_BACKUP_INTERVAL_HOURS must be >= 0"))
	}
	if c.StorageBackupKeepCount < 0 {
		errs = append(errs, errors.New("HEARD_STORAGE_BACKUP_KEEP_COUNT must be >= 0"))
	}

	return errors.Join(errs...)
}

func validateCloudProvider(name, raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", CloudProviderOpenAICompat, CloudProviderGemini:
		return nil
	default:
		return fmt.Errorf("unsupported %s %q (expected openai_compat or gemini)", name, raw)
	}
}

func validateReasoningEffort(name, raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "none", "minimal", "low", "medium", "high", "xhigh", "max", "omit", "default":
		return nil
	default:
		return fmt.Errorf("unsupported %s %q (expected none, minimal, low, medium, high, xhigh, max, omit, or default)", name, raw)
	}
}

func validateOptionalFloatRange(name string, opt OptionalFloat, minV, maxV float64) error {
	if !opt.Set || opt.Omit {
		return nil
	}
	if math.IsNaN(opt.Value) || math.IsInf(opt.Value, 0) || opt.Value < minV || opt.Value > maxV {
		return fmt.Errorf("%s must be between %g and %g", name, minV, maxV)
	}
	return nil
}

func parseOptionalFloatValue(name, raw string) (OptionalFloat, error) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "", "auto":
		return OptionalFloat{}, nil
	case "omit", "none", "off", "default":
		return OptionalFloat{Set: true, Omit: true}, nil
	default:
		f, err := strconv.ParseFloat(trimmed, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return OptionalFloat{}, fmt.Errorf("invalid %s %q (expected number or \"omit\")", name, raw)
		}
		return OptionalFloat{Set: true, Value: f}, nil
	}
}

func parseOptionalIntValue(name, raw string) (OptionalInt, error) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "", "auto":
		return OptionalInt{}, nil
	case "omit", "none", "off", "default":
		return OptionalInt{Set: true, Omit: true}, nil
	default:
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return OptionalInt{}, fmt.Errorf("invalid %s %q (expected integer or \"omit\")", name, raw)
		}
		return OptionalInt{Set: true, Value: n}, nil
	}
}

func validatePlaudConfigURL(envName, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s is required", envName)
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be a valid http(s) URL", envName)
	}
	if strings.TrimSpace(u.Hostname()) == "" || strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%s must contain a valid hostname", envName)
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("%s must have a valid port between 1 and 65535", envName)
		}
	}
	if u.User != nil {
		return fmt.Errorf("%s must not contain URL credentials", envName)
	}
	if u.RawQuery != "" {
		return fmt.Errorf("%s must not contain URL query parameters", envName)
	}
	if u.Fragment != "" {
		return fmt.Errorf("%s must not contain a URL fragment", envName)
	}
	return nil
}

func validateHTTPURL(envName, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fmt.Errorf("%s is required", envName)
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be a valid http(s) URL, got %q", envName, raw)
	}
	if strings.TrimSpace(u.Hostname()) == "" || strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%s must contain a valid hostname, got %q", envName, raw)
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("%s must have a valid port between 1 and 65535, got %q", envName, raw)
		}
	}
	if u.Fragment != "" {
		return fmt.Errorf("%s must not contain a URL fragment, got %q", envName, raw)
	}
	return nil
}

func sameURLOrigin(rawA, rawB string) bool {
	schemeA, hostA, portA, okA := normalizedHTTPOrigin(rawA)
	schemeB, hostB, portB, okB := normalizedHTTPOrigin(rawB)
	return okA && okB && schemeA == schemeB && hostA == hostB && portA == portB
}

func normalizedHTTPOrigin(raw string) (scheme, host, port string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", "", false
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", "", false
	}
	host = strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return "", "", "", false
	}
	port = u.Port()
	if port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", "", "", false
		}
		port = strconv.Itoa(p)
	} else if scheme == "https" {
		port = "443"
	} else {
		port = "80"
	}
	return scheme, host, port, true
}

func defaultConfig() Config {
	return Config{
		ListenAddr:                     DefaultListenAddr,
		DataDir:                        DefaultDataDir,
		InboxPollInterval:              DefaultInboxPollInterval,
		MaxUploadBytes:                 DefaultMaxUploadBytes,
		LocalInferMaxWindow:            DefaultLocalInferMaxWindow,
		ASRLanguage:                    DefaultASRLanguage,
		CorrectionMaxWindowTokens:      DefaultCorrectionMaxWindowTokens,
		CorrectionAudioMode:            DefaultCorrectionAudioMode,
		PipelineWorkers:                DefaultPipelineWorkers,
		PipelineLeaseTTL:               DefaultPipelineLeaseTTL,
		PipelinePollInterval:           DefaultPipelinePollInterval,
		FFmpegBin:                      DefaultFFmpegBin,
		ShortEpisodeMaxDuration:        DefaultShortEpisodeMaxDuration,
		ONNXThreads:                    DefaultONNXThreads,
		VADMode:                        DefaultVADMode,
		VADMinDuration:                 DefaultVADMinDuration,
		VADSileroThreshold:             DefaultVADSileroThreshold,
		VADMinGap:                      DefaultVADMinGap,
		VADMaxEpisodeDuration:          DefaultVADMaxEpisodeDuration,
		VADMinSpeechDuration:           DefaultVADMinSpeechDuration,
		VADPadding:                     DefaultVADPadding,
		VADFFmpegNoiseDB:               DefaultVADFFmpegNoiseDB,
		VADNearfieldAbsDB:              DefaultVADNearfieldAbsDB,
		VADNearfieldSNRDB:              DefaultVADNearfieldSNRDB,
		VADNearfieldMinLoudDuration:    DefaultVADNearfieldMinLoudDuration,
		VADNearfieldWindow:             DefaultVADNearfieldWindow,
		VADNearfieldNoiseWindow:        DefaultVADNearfieldNoiseWindow,
		VADSourceOverrides:             DefaultVADSourceOverrides(),
		PlaudAPIBaseURL:                DefaultPlaudAPIBaseURL,
		PlaudPollInterval:              DefaultPlaudPollInterval,
		AnkerLarkBin:                   DefaultAnkerLarkBin,
		AnkerLarkOwnerIDs:              DefaultAnkerLarkOwnerIDs,
		AnkerLarkFilterMode:            DefaultAnkerLarkFilterMode,
		AnkerLarkPollInterval:          DefaultAnkerLarkPollInterval,
		AnkerLarkCommandTimeout:        DefaultAnkerLarkCommandTimeout,
		VoiceprintMode:                 DefaultVoiceprintMode,
		VoiceprintHighThreshold:        DefaultVoiceprintHighThreshold,
		VoiceprintLowThreshold:         DefaultVoiceprintLowThreshold,
		VoiceprintMargin:               DefaultVoiceprintMargin,
		VoiceprintAutoBindSelf:         DefaultVoiceprintAutoBindSelf,
		VoiceprintMaxSamplesPerSpeaker: DefaultVoiceprintMaxSamplesPerSpk,
		VoiceprintTimeout:              DefaultVoiceprintTimeout,
		StorageBackupKeepCount:         DefaultStorageBackupKeepCount,
	}
}

func Load(args []string, getenv func(string) string) (Config, error) {
	return LoadLookup(args, func(key string) (string, bool) {
		if getenv == nil {
			return "", false
		}
		v := getenv(key)
		if v == "" {
			return "", false
		}
		return v, true
	})
}

type flagOverrides struct {
	configPath              string
	correctionEnabled       bool
	vadNearfieldSources     string
	llmTemperature          string
	llmTopP                 string
	llmMaxCompletionTokens  int
	llmMaxTokens            int
	llmSeed                 string
	corrTemperature         string
	corrTopP                string
	corrMaxCompletionTokens int
	corrMaxTokens           int
	corrSeed                string
	corrTimeout             time.Duration
}

func LoadLookup(args []string, lookupEnv func(string) (string, bool)) (Config, error) {
	cfg, err := LoadLookupUnvalidated(args, lookupEnv)
	if err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadLookupUnvalidated loads defaults, static YAML, env vars, and CLI flags with full
// field-source tracking without running cross-field pipeline validation yet. Servers
// call ValidateBootstrap(), open SQLite, merge runtime_settings, and then call Validate().
func LoadLookupUnvalidated(args []string, lookupEnv func(string) (string, bool)) (Config, error) {
	var (
		flagCfg = defaultConfig()
		ov      flagOverrides
	)
	fs := flag.NewFlagSet("heard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bindFlags(fs, &flagCfg, &ov)

	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	// Layer 1: built-in defaults + optional container/deployment default envs (below config.yaml).
	cfg := defaultConfig()
	if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_DEFAULT_LISTEN_ADDR"); ok {
		cfg.ListenAddr = v
	}
	if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_DEFAULT_DATA_DIR"); ok {
		cfg.DataDir = v
		cfg.DataDirExplicit = true
	}
	if v, ok := lookupNonEmptyEnv(lookupEnv, "TZ"); ok {
		cfg.Timezone = v
	}

	// Bootstrap config file path: explicit --config / HEARD_CONFIG (required), or probe <data-dir>/config.yaml (optional).
	var (
		configPath         string
		explicitConfigPath bool
	)
	if visited["config"] {
		configPath = strings.TrimSpace(ov.configPath)
		if configPath == "" {
			return Config{}, errors.New("--config path must not be empty")
		}
		explicitConfigPath = true
	} else if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_CONFIG"); ok {
		configPath = v
		explicitConfigPath = true
	} else {
		bootstrapDataDir := cfg.DataDir
		if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_DATA_DIR"); ok {
			bootstrapDataDir = v
		}
		if visited["data-dir"] {
			bootstrapDataDir = strings.TrimSpace(flagCfg.DataDir)
		}
		if bootstrapDataDir != "" {
			configPath = filepath.Join(bootstrapDataDir, "config.yaml")
		}
	}

	// Layer 2: static YAML config file.
	if configPath != "" {
		fc, perm, err := loadFileConfig(configPath)
		if err != nil {
			if explicitConfigPath || !errors.Is(err, os.ErrNotExist) {
				return Config{}, err
			}
		} else {
			cfg.ConfigFile = filepath.Clean(configPath)
			cfg.ConfigFilePerm = perm
			cfg.ConfigFilePermissionsInsecure = hasInsecureSecretPermissions(&fc, perm)
			fc.apply(&cfg)
		}
	}

	// Layer 3: explicit non-empty environment variables.
	if err := applyEnv(&cfg, lookupEnv); err != nil {
		return Config{}, err
	}

	// Layer 4: explicit CLI flags only (unset flags never clobber YAML or Env values).
	if err := applyVisitedFlags(&cfg, flagCfg, ov, visited); err != nil {
		return Config{}, err
	}

	normalizeConfig(&cfg)
	return cfg, nil
}

func lookupNonEmptyEnv(lookupEnv func(string) (string, bool), key string) (string, bool) {
	if lookupEnv == nil {
		return "", false
	}
	raw, ok := lookupEnv(key)
	if !ok {
		return "", false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

func applyEnv(cfg *Config, lookupEnv func(string) (string, bool)) error {
	applyEnvString := func(key string, dst *string) {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			*dst = v
		}
	}
	applyEnvDuration := func(key string, dst *time.Duration) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			d, err := time.ParseDuration(v)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = d
		}
		return nil
	}
	applyEnvInt := func(key string, dst *int) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = n
		}
		return nil
	}
	applyEnvInt64 := func(key string, dst *int64) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = n
		}
		return nil
	}
	applyEnvBool := func(key string, dst *bool) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = b
		}
		return nil
	}
	applyEnvFloat64 := func(key string, dst *float64) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			f, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = f
		}
		return nil
	}
	applyEnvIntPtr := func(key string, dst **int) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = new(n)
		}
		return nil
	}
	applyEnvDurationPtr := func(key string, dst **time.Duration) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			d, err := time.ParseDuration(v)
			if err != nil {
				return fmt.Errorf("invalid %s %q: %w", key, v, err)
			}
			*dst = new(d)
		}
		return nil
	}
	applyEnvOptionalFloat := func(key string, dst *OptionalFloat) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			parsed, err := parseOptionalFloatValue(key, v)
			if err != nil {
				return err
			}
			*dst = parsed
		}
		return nil
	}
	applyEnvOptionalInt := func(key string, dst *OptionalInt) error {
		if v, ok := lookupNonEmptyEnv(lookupEnv, key); ok {
			parsed, err := parseOptionalIntValue(key, v)
			if err != nil {
				return err
			}
			*dst = parsed
		}
		return nil
	}

	applyEnvString("HEARD_LISTEN_ADDR", &cfg.ListenAddr)
	if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_DATA_DIR"); ok {
		cfg.DataDir = v
		cfg.DataDirExplicit = true
	}
	applyEnvString("HEARD_TIMEZONE", &cfg.Timezone)
	applyEnvString("HEARD_INBOX_DIR", &cfg.InboxDir)
	if err := applyEnvDuration("HEARD_INBOX_POLL_INTERVAL", &cfg.InboxPollInterval); err != nil {
		return err
	}
	applyEnvString("HEARD_AUTH_TOKEN", &cfg.AuthToken)
	if err := applyEnvInt64("HEARD_MAX_UPLOAD_BYTES", &cfg.MaxUploadBytes); err != nil {
		return err
	}

	applyEnvStringLocked := func(envKey, fieldKey string, dst *string) {
		if v, ok := lookupNonEmptyEnv(lookupEnv, envKey); ok {
			*dst = v
			cfg.setFieldSource(fieldKey, "env_locked")
		}
	}

	applyEnvStringLocked("HEARD_LOCAL_INFER_URL", "local_infer.url", &cfg.LocalInferURL)
	applyEnvStringLocked("HEARD_LOCAL_INFER_API_KEY", "local_infer.api_key", &cfg.LocalInferAPIKey)
	if err := applyEnvDuration("HEARD_LOCAL_INFER_MAX_WINDOW", &cfg.LocalInferMaxWindow); err != nil {
		return err
	}

	applyEnvStringLocked("HEARD_ASR_PROVIDER", "asr_mode", &cfg.ASRProvider)
	applyEnvString("HEARD_ASR_BASE_URL", &cfg.ASRBaseURL)
	applyEnvString("HEARD_ASR_API_KEY", &cfg.ASRAPIKey)
	applyEnvString("HEARD_ASR_MODEL", &cfg.ASRModel)
	applyEnvString("HEARD_ASR_LANGUAGE", &cfg.ASRLanguage)
	applyEnvString("HEARD_ASR_RESPONSE_FORMAT", &cfg.ASRResponseFormat)
	if err := applyEnvDuration("HEARD_ASR_TIMEOUT", &cfg.ASRTimeout); err != nil {
		return err
	}
	applyEnvStringLocked("HEARD_ASR_SEED_API_KEY", "seed_asr.api_key", &cfg.ASRSeedAPIKey)
	applyEnvStringLocked("HEARD_ASR_SEED_RESOURCE_ID", "seed_asr.resource_id", &cfg.ASRSeedResourceID)
	applyEnvStringLocked("HEARD_ASR_SEED_BASE_URL", "seed_asr.base_url", &cfg.ASRSeedBaseURL)
	if err := applyEnvDuration("HEARD_ASR_SEED_TIMEOUT", &cfg.ASRSeedTimeout); err != nil {
		return err
	}
	applyEnvString("HEARD_EMBEDDING_PROVIDER", &cfg.EmbeddingProvider)
	applyEnvString("HEARD_EMBEDDING_BASE_URL", &cfg.EmbeddingBaseURL)
	applyEnvString("HEARD_EMBEDDING_API_KEY", &cfg.EmbeddingAPIKey)
	applyEnvString("HEARD_EMBEDDING_MODEL", &cfg.EmbeddingModel)
	applyEnvStringLocked("HEARD_LLM_PROVIDER", "llm.provider", &cfg.LLMProvider)
	applyEnvStringLocked("HEARD_LLM_BASE_URL", "llm.base_url", &cfg.LLMBaseURL)
	applyEnvStringLocked("HEARD_LLM_API_KEY", "llm.api_key", &cfg.LLMAPIKey)
	applyEnvStringLocked("HEARD_LLM_MODEL", "llm.model", &cfg.LLMModel)
	applyEnvStringLocked("HEARD_LLM_REASONING_EFFORT", "llm.reasoning_effort", &cfg.LLMReasoningEffort)
	if err := applyEnvOptionalFloat("HEARD_LLM_TEMPERATURE", &cfg.LLMTemperature); err != nil {
		return err
	}
	if err := applyEnvOptionalFloat("HEARD_LLM_TOP_P", &cfg.LLMTopP); err != nil {
		return err
	}
	if err := applyEnvIntPtr("HEARD_LLM_MAX_COMPLETION_TOKENS", &cfg.LLMMaxCompletionTokens); err != nil {
		return err
	}
	if err := applyEnvIntPtr("HEARD_LLM_MAX_TOKENS", &cfg.LLMMaxTokens); err != nil {
		return err
	}
	if err := applyEnvOptionalInt("HEARD_LLM_SEED", &cfg.LLMSeed); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_LLM_TIMEOUT", &cfg.LLMTimeout); err != nil {
		return err
	}
	if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_CORRECTION_ENABLED"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid HEARD_CORRECTION_ENABLED %q: %w", v, err)
		}
		cfg.CorrectionEnabled = new(b)
		cfg.setFieldSource("correction.enabled", "env_locked")
	}
	applyEnvStringLocked("HEARD_CORRECTION_PROVIDER", "correction.provider", &cfg.CorrectionProvider)
	applyEnvStringLocked("HEARD_LLM_CORRECT_BASE_URL", "correction.base_url", &cfg.CorrectionBaseURL)
	applyEnvStringLocked("HEARD_LLM_CORRECT_API_KEY", "correction.api_key", &cfg.CorrectionAPIKey)
	applyEnvStringLocked("HEARD_LLM_CORRECT_MODEL", "correction.model", &cfg.CorrectionModel)
	applyEnvStringLocked("HEARD_LLM_CORRECT_REASONING_EFFORT", "correction.reasoning_effort", &cfg.CorrectionReasoningEffort)
	if err := applyEnvOptionalFloat("HEARD_LLM_CORRECT_TEMPERATURE", &cfg.CorrectionTemperature); err != nil {
		return err
	}
	if err := applyEnvOptionalFloat("HEARD_LLM_CORRECT_TOP_P", &cfg.CorrectionTopP); err != nil {
		return err
	}
	if err := applyEnvIntPtr("HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS", &cfg.CorrectionMaxCompletionTokens); err != nil {
		return err
	}
	if err := applyEnvIntPtr("HEARD_LLM_CORRECT_MAX_TOKENS", &cfg.CorrectionMaxTokens); err != nil {
		return err
	}
	if err := applyEnvOptionalInt("HEARD_LLM_CORRECT_SEED", &cfg.CorrectionSeed); err != nil {
		return err
	}
	if err := applyEnvDurationPtr("HEARD_LLM_CORRECT_TIMEOUT", &cfg.CorrectionTimeout); err != nil {
		return err
	}
	if err := applyEnvInt("HEARD_CORRECTION_MAX_WINDOW_TOKENS", &cfg.CorrectionMaxWindowTokens); err != nil {
		return err
	}
	if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_CORRECTION_AUDIO_GROUNDED"); ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid HEARD_CORRECTION_AUDIO_GROUNDED %q: %w", v, err)
		}
		cfg.CorrectionAudioGrounded = b
		cfg.setFieldSource("correction.audio_grounded", "env_locked")
	}
	applyEnvStringLocked("HEARD_CORRECTION_AUDIO_MODE", "correction.audio_mode", &cfg.CorrectionAudioMode)
	if err := applyEnvInt("HEARD_PIPELINE_WORKERS", &cfg.PipelineWorkers); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_PIPELINE_LEASE_TTL", &cfg.PipelineLeaseTTL); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_PIPELINE_POLL_INTERVAL", &cfg.PipelinePollInterval); err != nil {
		return err
	}
	applyEnvString("HEARD_FFMPEG_BIN", &cfg.FFmpegBin)
	if err := applyEnvDuration("HEARD_SHORT_EPISODE_MAX_DURATION", &cfg.ShortEpisodeMaxDuration); err != nil {
		return err
	}

	applyEnvString("HEARD_ONNX_BIN", &cfg.ONNXBin)
	applyEnvString("HEARD_ONNX_VAD_MODEL", &cfg.ONNXVADModel)
	applyEnvString("HEARD_ONNX_SPEAKER_MODEL", &cfg.ONNXSpeakerModel)
	if err := applyEnvInt("HEARD_ONNX_THREADS", &cfg.ONNXThreads); err != nil {
		return err
	}

	applyEnvString("HEARD_VAD_MODE", &cfg.VADMode)
	if err := applyEnvDuration("HEARD_VAD_MIN_DURATION", &cfg.VADMinDuration); err != nil {
		return err
	}
	if err := applyEnvFloat64("HEARD_VAD_SILERO_THRESHOLD", &cfg.VADSileroThreshold); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_MIN_GAP", &cfg.VADMinGap); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_MAX_EPISODE_DURATION", &cfg.VADMaxEpisodeDuration); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_MIN_SPEECH_DURATION", &cfg.VADMinSpeechDuration); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_PADDING", &cfg.VADPadding); err != nil {
		return err
	}
	if err := applyEnvFloat64("HEARD_VAD_FFMPEG_NOISE_DB", &cfg.VADFFmpegNoiseDB); err != nil {
		return err
	}
	if v, ok := lookupNonEmptyEnv(lookupEnv, "HEARD_VAD_NEARFIELD_FILTER_SOURCES"); ok {
		cfg.VADNearfieldFilterSources = NormalizeSourceTypeList([]string{v})
	}
	if err := applyEnvFloat64("HEARD_VAD_NEARFIELD_ABS_DB", &cfg.VADNearfieldAbsDB); err != nil {
		return err
	}
	if err := applyEnvFloat64("HEARD_VAD_NEARFIELD_SNR_DB", &cfg.VADNearfieldSNRDB); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_NEARFIELD_MIN_LOUD_DURATION", &cfg.VADNearfieldMinLoudDuration); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_NEARFIELD_WINDOW", &cfg.VADNearfieldWindow); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_NEARFIELD_NOISE_WINDOW", &cfg.VADNearfieldNoiseWindow); err != nil {
		return err
	}

	if err := applyEnvBool("HEARD_PLAUD_ENABLED", &cfg.PlaudEnabled); err != nil {
		return err
	}
	applyEnvString("HEARD_PLAUD_API_BASE", &cfg.PlaudAPIBaseURL)
	applyEnvString("HEARD_PLAUD_READ_API_BASE", &cfg.PlaudReadAPIBaseURL)
	applyEnvString("HEARD_PLAUD_REFRESH_URL", &cfg.PlaudRefreshURL)
	applyEnvString("HEARD_PLAUD_TOKEN_FILE", &cfg.PlaudTokenFile)
	applyEnvString("HEARD_PLAUD_CLIENT_ID", &cfg.PlaudClientID)
	if err := applyEnvDuration("HEARD_PLAUD_POLL_INTERVAL", &cfg.PlaudPollInterval); err != nil {
		return err
	}

	if err := applyEnvBool("HEARD_ANKER_LARK_ENABLED", &cfg.AnkerLarkEnabled); err != nil {
		return err
	}
	applyEnvString("HEARD_ANKER_LARK_BIN", &cfg.AnkerLarkBin)
	applyEnvString("HEARD_ANKER_LARK_PROFILE", &cfg.AnkerLarkProfile)
	applyEnvString("HEARD_ANKER_LARK_OWNER_IDS", &cfg.AnkerLarkOwnerIDs)
	applyEnvString("HEARD_ANKER_LARK_FILTER_MODE", &cfg.AnkerLarkFilterMode)
	if err := applyEnvDuration("HEARD_ANKER_LARK_POLL_INTERVAL", &cfg.AnkerLarkPollInterval); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_ANKER_LARK_COMMAND_TIMEOUT", &cfg.AnkerLarkCommandTimeout); err != nil {
		return err
	}

	applyEnvString("HEARD_VOICEPRINT_MODE", &cfg.VoiceprintMode)
	applyEnvString("HEARD_VOICEPRINT_ENDPOINT", &cfg.VoiceprintEndpoint)
	applyEnvString("HEARD_VOICEPRINT_MODEL_ID", &cfg.VoiceprintModelID)
	if err := applyEnvFloat64("HEARD_VOICEPRINT_HIGH_THRESHOLD", &cfg.VoiceprintHighThreshold); err != nil {
		return err
	}
	if err := applyEnvFloat64("HEARD_VOICEPRINT_LOW_THRESHOLD", &cfg.VoiceprintLowThreshold); err != nil {
		return err
	}
	if err := applyEnvFloat64("HEARD_VOICEPRINT_MARGIN", &cfg.VoiceprintMargin); err != nil {
		return err
	}
	if err := applyEnvBool("HEARD_VOICEPRINT_AUTO_BIND_SELF", &cfg.VoiceprintAutoBindSelf); err != nil {
		return err
	}
	if err := applyEnvInt("HEARD_VOICEPRINT_MAX_SAMPLES_PER_SPEAKER", &cfg.VoiceprintMaxSamplesPerSpeaker); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VOICEPRINT_TIMEOUT", &cfg.VoiceprintTimeout); err != nil {
		return err
	}

	if err := applyEnvInt("HEARD_STORAGE_PRUNE_NOISE_AFTER_DAYS", &cfg.StoragePruneNoiseAfterDays); err != nil {
		return err
	}
	if err := applyEnvInt("HEARD_STORAGE_PRUNE_DUPLICATES_AFTER_DAYS", &cfg.StoragePruneDuplicatesAfterDays); err != nil {
		return err
	}
	applyEnvString("HEARD_STORAGE_BACKUP_DIR", &cfg.StorageBackupDir)
	if err := applyEnvInt("HEARD_STORAGE_BACKUP_INTERVAL_HOURS", &cfg.StorageBackupIntervalHours); err != nil {
		return err
	}
	if err := applyEnvInt("HEARD_STORAGE_BACKUP_KEEP_COUNT", &cfg.StorageBackupKeepCount); err != nil {
		return err
	}

	return nil
}

func applyVisitedFlags(cfg *Config, flagCfg Config, ov flagOverrides, visited map[string]bool) error {
	for name := range visited {
		switch name {
		case "config":
		case "listen":
			cfg.ListenAddr = flagCfg.ListenAddr
		case "data-dir":
			cfg.DataDir = flagCfg.DataDir
			cfg.DataDirExplicit = true
		case "timezone":
			cfg.Timezone = flagCfg.Timezone
		case "inbox-dir":
			cfg.InboxDir = flagCfg.InboxDir
		case "inbox-poll-interval":
			cfg.InboxPollInterval = flagCfg.InboxPollInterval
		case "auth-token":
			cfg.AuthToken = flagCfg.AuthToken
		case "max-upload-bytes":
			cfg.MaxUploadBytes = flagCfg.MaxUploadBytes
		case "local-infer-url":
			cfg.LocalInferURL = flagCfg.LocalInferURL
			cfg.setFieldSource("local_infer.url", "env_locked")
		case "local-infer-api-key":
			cfg.LocalInferAPIKey = flagCfg.LocalInferAPIKey
			cfg.setFieldSource("local_infer.api_key", "env_locked")
		case "local-infer-max-window":
			cfg.LocalInferMaxWindow = flagCfg.LocalInferMaxWindow
		case "asr-provider":
			cfg.ASRProvider = flagCfg.ASRProvider
			cfg.setFieldSource("asr_mode", "env_locked")
		case "asr-base-url":
			cfg.ASRBaseURL = flagCfg.ASRBaseURL
		case "asr-api-key":
			cfg.ASRAPIKey = flagCfg.ASRAPIKey
		case "asr-model":
			cfg.ASRModel = flagCfg.ASRModel
		case "asr-language":
			cfg.ASRLanguage = flagCfg.ASRLanguage
		case "asr-response-format":
			cfg.ASRResponseFormat = flagCfg.ASRResponseFormat
		case "asr-timeout":
			cfg.ASRTimeout = flagCfg.ASRTimeout
		case "asr-seed-api-key":
			cfg.ASRSeedAPIKey = flagCfg.ASRSeedAPIKey
			cfg.setFieldSource("seed_asr.api_key", "env_locked")
		case "asr-seed-resource-id":
			cfg.ASRSeedResourceID = flagCfg.ASRSeedResourceID
			cfg.setFieldSource("seed_asr.resource_id", "env_locked")
		case "asr-seed-base-url":
			cfg.ASRSeedBaseURL = flagCfg.ASRSeedBaseURL
			cfg.setFieldSource("seed_asr.base_url", "env_locked")
		case "asr-seed-timeout":
			cfg.ASRSeedTimeout = flagCfg.ASRSeedTimeout
		case "embedding-provider":
			cfg.EmbeddingProvider = flagCfg.EmbeddingProvider
		case "embedding-base-url":
			cfg.EmbeddingBaseURL = flagCfg.EmbeddingBaseURL
		case "embedding-api-key":
			cfg.EmbeddingAPIKey = flagCfg.EmbeddingAPIKey
		case "embedding-model":
			cfg.EmbeddingModel = flagCfg.EmbeddingModel
		case "llm-provider":
			cfg.LLMProvider = flagCfg.LLMProvider
			cfg.setFieldSource("llm.provider", "env_locked")
		case "llm-base-url":
			cfg.LLMBaseURL = flagCfg.LLMBaseURL
			cfg.setFieldSource("llm.base_url", "env_locked")
		case "llm-api-key":
			cfg.LLMAPIKey = flagCfg.LLMAPIKey
			cfg.setFieldSource("llm.api_key", "env_locked")
		case "llm-model":
			cfg.LLMModel = flagCfg.LLMModel
			cfg.setFieldSource("llm.model", "env_locked")
		case "llm-reasoning-effort":
			cfg.LLMReasoningEffort = flagCfg.LLMReasoningEffort
			cfg.setFieldSource("llm.reasoning_effort", "env_locked")
		case "llm-temperature":
			parsed, err := parseOptionalFloatValue("--llm-temperature", ov.llmTemperature)
			if err != nil {
				return err
			}
			cfg.LLMTemperature = parsed
		case "llm-top-p":
			parsed, err := parseOptionalFloatValue("--llm-top-p", ov.llmTopP)
			if err != nil {
				return err
			}
			cfg.LLMTopP = parsed
		case "llm-max-completion-tokens":
			cfg.LLMMaxCompletionTokens = new(ov.llmMaxCompletionTokens)
		case "llm-max-tokens":
			cfg.LLMMaxTokens = new(ov.llmMaxTokens)
		case "llm-seed":
			parsed, err := parseOptionalIntValue("--llm-seed", ov.llmSeed)
			if err != nil {
				return err
			}
			cfg.LLMSeed = parsed
		case "llm-timeout":
			cfg.LLMTimeout = flagCfg.LLMTimeout
		case "correction-enabled":
			cfg.CorrectionEnabled = new(ov.correctionEnabled)
			cfg.setFieldSource("correction.enabled", "env_locked")
		case "correction-provider":
			cfg.CorrectionProvider = flagCfg.CorrectionProvider
			cfg.setFieldSource("correction.provider", "env_locked")
		case "llm-correct-base-url":
			cfg.CorrectionBaseURL = flagCfg.CorrectionBaseURL
			cfg.setFieldSource("correction.base_url", "env_locked")
		case "llm-correct-api-key":
			cfg.CorrectionAPIKey = flagCfg.CorrectionAPIKey
			cfg.setFieldSource("correction.api_key", "env_locked")
		case "llm-correct-model":
			cfg.CorrectionModel = flagCfg.CorrectionModel
			cfg.setFieldSource("correction.model", "env_locked")
		case "llm-correct-reasoning-effort":
			cfg.CorrectionReasoningEffort = flagCfg.CorrectionReasoningEffort
			cfg.setFieldSource("correction.reasoning_effort", "env_locked")
		case "llm-correct-temperature":
			parsed, err := parseOptionalFloatValue("--llm-correct-temperature", ov.corrTemperature)
			if err != nil {
				return err
			}
			cfg.CorrectionTemperature = parsed
		case "llm-correct-top-p":
			parsed, err := parseOptionalFloatValue("--llm-correct-top-p", ov.corrTopP)
			if err != nil {
				return err
			}
			cfg.CorrectionTopP = parsed
		case "llm-correct-max-completion-tokens":
			cfg.CorrectionMaxCompletionTokens = new(ov.corrMaxCompletionTokens)
		case "llm-correct-max-tokens":
			cfg.CorrectionMaxTokens = new(ov.corrMaxTokens)
		case "llm-correct-seed":
			parsed, err := parseOptionalIntValue("--llm-correct-seed", ov.corrSeed)
			if err != nil {
				return err
			}
			cfg.CorrectionSeed = parsed
		case "llm-correct-timeout":
			cfg.CorrectionTimeout = new(ov.corrTimeout)
		case "correction-max-window-tokens":
			cfg.CorrectionMaxWindowTokens = flagCfg.CorrectionMaxWindowTokens
		case "correction-audio-grounded":
			cfg.CorrectionAudioGrounded = flagCfg.CorrectionAudioGrounded
			cfg.setFieldSource("correction.audio_grounded", "env_locked")
		case "correction-audio-mode":
			cfg.CorrectionAudioMode = flagCfg.CorrectionAudioMode
			cfg.setFieldSource("correction.audio_mode", "env_locked")
		case "pipeline-workers":
			cfg.PipelineWorkers = flagCfg.PipelineWorkers
		case "pipeline-lease-ttl":
			cfg.PipelineLeaseTTL = flagCfg.PipelineLeaseTTL
		case "pipeline-poll-interval":
			cfg.PipelinePollInterval = flagCfg.PipelinePollInterval
		case "ffmpeg-bin":
			cfg.FFmpegBin = flagCfg.FFmpegBin
		case "short-episode-max-duration":
			cfg.ShortEpisodeMaxDuration = flagCfg.ShortEpisodeMaxDuration
		case "onnx-bin":
			cfg.ONNXBin = flagCfg.ONNXBin
		case "onnx-vad-model":
			cfg.ONNXVADModel = flagCfg.ONNXVADModel
		case "onnx-speaker-model":
			cfg.ONNXSpeakerModel = flagCfg.ONNXSpeakerModel
		case "onnx-threads":
			cfg.ONNXThreads = flagCfg.ONNXThreads
		case "vad-mode":
			cfg.VADMode = flagCfg.VADMode
		case "vad-min-duration":
			cfg.VADMinDuration = flagCfg.VADMinDuration
		case "vad-silero-threshold":
			cfg.VADSileroThreshold = flagCfg.VADSileroThreshold
		case "vad-min-gap":
			cfg.VADMinGap = flagCfg.VADMinGap
		case "vad-max-episode-duration":
			cfg.VADMaxEpisodeDuration = flagCfg.VADMaxEpisodeDuration
		case "vad-min-speech-duration":
			cfg.VADMinSpeechDuration = flagCfg.VADMinSpeechDuration
		case "vad-padding":
			cfg.VADPadding = flagCfg.VADPadding
		case "vad-ffmpeg-noise-db":
			cfg.VADFFmpegNoiseDB = flagCfg.VADFFmpegNoiseDB
		case "vad-nearfield-filter-sources":
			cfg.VADNearfieldFilterSources = NormalizeSourceTypeList([]string{ov.vadNearfieldSources})
		case "vad-nearfield-abs-db":
			cfg.VADNearfieldAbsDB = flagCfg.VADNearfieldAbsDB
		case "vad-nearfield-snr-db":
			cfg.VADNearfieldSNRDB = flagCfg.VADNearfieldSNRDB
		case "vad-nearfield-min-loud-duration":
			cfg.VADNearfieldMinLoudDuration = flagCfg.VADNearfieldMinLoudDuration
		case "vad-nearfield-window":
			cfg.VADNearfieldWindow = flagCfg.VADNearfieldWindow
		case "vad-nearfield-noise-window":
			cfg.VADNearfieldNoiseWindow = flagCfg.VADNearfieldNoiseWindow
		case "plaud-enabled":
			cfg.PlaudEnabled = flagCfg.PlaudEnabled
		case "plaud-api-base":
			cfg.PlaudAPIBaseURL = flagCfg.PlaudAPIBaseURL
		case "plaud-read-api-base":
			cfg.PlaudReadAPIBaseURL = flagCfg.PlaudReadAPIBaseURL
		case "plaud-refresh-url":
			cfg.PlaudRefreshURL = flagCfg.PlaudRefreshURL
		case "plaud-token-file":
			cfg.PlaudTokenFile = flagCfg.PlaudTokenFile
		case "plaud-client-id":
			cfg.PlaudClientID = flagCfg.PlaudClientID
		case "plaud-poll-interval":
			cfg.PlaudPollInterval = flagCfg.PlaudPollInterval
		case "anker-lark-enabled":
			cfg.AnkerLarkEnabled = flagCfg.AnkerLarkEnabled
		case "anker-lark-bin":
			cfg.AnkerLarkBin = flagCfg.AnkerLarkBin
		case "anker-lark-profile":
			cfg.AnkerLarkProfile = flagCfg.AnkerLarkProfile
		case "anker-lark-owner-ids":
			cfg.AnkerLarkOwnerIDs = flagCfg.AnkerLarkOwnerIDs
		case "anker-lark-filter-mode":
			cfg.AnkerLarkFilterMode = flagCfg.AnkerLarkFilterMode
		case "anker-lark-poll-interval":
			cfg.AnkerLarkPollInterval = flagCfg.AnkerLarkPollInterval
		case "anker-lark-command-timeout":
			cfg.AnkerLarkCommandTimeout = flagCfg.AnkerLarkCommandTimeout
		case "voiceprint-mode":
			cfg.VoiceprintMode = flagCfg.VoiceprintMode
		case "voiceprint-endpoint":
			cfg.VoiceprintEndpoint = flagCfg.VoiceprintEndpoint
		case "voiceprint-model-id":
			cfg.VoiceprintModelID = flagCfg.VoiceprintModelID
		case "voiceprint-high-threshold":
			cfg.VoiceprintHighThreshold = flagCfg.VoiceprintHighThreshold
		case "voiceprint-low-threshold":
			cfg.VoiceprintLowThreshold = flagCfg.VoiceprintLowThreshold
		case "voiceprint-margin":
			cfg.VoiceprintMargin = flagCfg.VoiceprintMargin
		case "voiceprint-auto-bind-self":
			cfg.VoiceprintAutoBindSelf = flagCfg.VoiceprintAutoBindSelf
		case "voiceprint-max-samples-per-speaker":
			cfg.VoiceprintMaxSamplesPerSpeaker = flagCfg.VoiceprintMaxSamplesPerSpeaker
		case "voiceprint-timeout":
			cfg.VoiceprintTimeout = flagCfg.VoiceprintTimeout
		case "storage-prune-noise-after-days":
			cfg.StoragePruneNoiseAfterDays = flagCfg.StoragePruneNoiseAfterDays
		case "storage-prune-duplicates-after-days":
			cfg.StoragePruneDuplicatesAfterDays = flagCfg.StoragePruneDuplicatesAfterDays
		case "storage-backup-dir":
			cfg.StorageBackupDir = flagCfg.StorageBackupDir
		case "storage-backup-interval-hours":
			cfg.StorageBackupIntervalHours = flagCfg.StorageBackupIntervalHours
		case "storage-backup-keep-count":
			cfg.StorageBackupKeepCount = flagCfg.StorageBackupKeepCount
		}
	}
	return nil
}

func normalizeConfig(cfg *Config) {
	cfg.ListenAddr = strings.TrimSpace(cfg.ListenAddr)
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.Timezone = strings.TrimSpace(cfg.Timezone)
	cfg.InboxDir = strings.TrimSpace(cfg.InboxDir)
	cfg.AuthToken = strings.TrimSpace(cfg.AuthToken)
	cfg.LocalInferURL = strings.TrimSpace(cfg.LocalInferURL)
	cfg.LocalInferAPIKey = strings.TrimSpace(cfg.LocalInferAPIKey)
	cfg.ASRProvider = strings.ToLower(strings.TrimSpace(cfg.ASRProvider))
	cfg.ASRBaseURL = strings.TrimSpace(cfg.ASRBaseURL)
	cfg.ASRAPIKey = strings.TrimSpace(cfg.ASRAPIKey)
	cfg.ASRModel = strings.TrimSpace(cfg.ASRModel)
	cfg.ASRLanguage = strings.TrimSpace(cfg.ASRLanguage)
	cfg.ASRResponseFormat = strings.ToLower(strings.TrimSpace(cfg.ASRResponseFormat))
	cfg.ASRSeedAPIKey = strings.TrimSpace(cfg.ASRSeedAPIKey)
	cfg.ASRSeedResourceID = strings.TrimSpace(cfg.ASRSeedResourceID)
	cfg.ASRSeedBaseURL = strings.TrimSpace(cfg.ASRSeedBaseURL)
	cfg.EmbeddingProvider = strings.ToLower(strings.TrimSpace(cfg.EmbeddingProvider))
	cfg.EmbeddingBaseURL = strings.TrimSpace(cfg.EmbeddingBaseURL)
	cfg.EmbeddingAPIKey = strings.TrimSpace(cfg.EmbeddingAPIKey)
	cfg.EmbeddingModel = strings.TrimSpace(cfg.EmbeddingModel)
	cfg.LLMProvider = strings.ToLower(strings.TrimSpace(cfg.LLMProvider))
	cfg.LLMBaseURL = strings.TrimSpace(cfg.LLMBaseURL)
	cfg.LLMAPIKey = strings.TrimSpace(cfg.LLMAPIKey)
	cfg.LLMModel = strings.TrimSpace(cfg.LLMModel)
	cfg.LLMReasoningEffort = strings.ToLower(strings.TrimSpace(cfg.LLMReasoningEffort))
	cfg.CorrectionProvider = strings.ToLower(strings.TrimSpace(cfg.CorrectionProvider))
	cfg.CorrectionBaseURL = strings.TrimSpace(cfg.CorrectionBaseURL)
	cfg.CorrectionAPIKey = strings.TrimSpace(cfg.CorrectionAPIKey)
	cfg.CorrectionModel = strings.TrimSpace(cfg.CorrectionModel)
	cfg.CorrectionReasoningEffort = strings.ToLower(strings.TrimSpace(cfg.CorrectionReasoningEffort))
	cfg.CorrectionAudioMode = strings.ToLower(strings.TrimSpace(cfg.CorrectionAudioMode))
	if cfg.CorrectionAudioMode == "" {
		cfg.CorrectionAudioMode = DefaultCorrectionAudioMode
	}
	cfg.FFmpegBin = strings.TrimSpace(cfg.FFmpegBin)
	cfg.ONNXBin = strings.TrimSpace(cfg.ONNXBin)
	cfg.ONNXVADModel = strings.TrimSpace(cfg.ONNXVADModel)
	cfg.ONNXSpeakerModel = strings.TrimSpace(cfg.ONNXSpeakerModel)
	cfg.VADMode = strings.ToLower(strings.TrimSpace(cfg.VADMode))
	cfg.VADNearfieldFilterSources = NormalizeSourceTypeList(cfg.VADNearfieldFilterSources)
	cfg.PlaudAPIBaseURL = strings.TrimSpace(cfg.PlaudAPIBaseURL)
	cfg.PlaudReadAPIBaseURL = strings.TrimSpace(cfg.PlaudReadAPIBaseURL)
	cfg.PlaudRefreshURL = strings.TrimSpace(cfg.PlaudRefreshURL)
	cfg.PlaudTokenFile = strings.TrimSpace(cfg.PlaudTokenFile)
	cfg.PlaudClientID = strings.TrimSpace(cfg.PlaudClientID)
	cfg.AnkerLarkBin = strings.TrimSpace(cfg.AnkerLarkBin)
	cfg.AnkerLarkProfile = strings.TrimSpace(cfg.AnkerLarkProfile)
	cfg.AnkerLarkOwnerIDs = strings.TrimSpace(cfg.AnkerLarkOwnerIDs)
	cfg.AnkerLarkFilterMode = strings.ToLower(strings.TrimSpace(cfg.AnkerLarkFilterMode))
	cfg.VoiceprintMode = strings.ToLower(strings.TrimSpace(cfg.VoiceprintMode))
	if cfg.VoiceprintMode == "" {
		cfg.VoiceprintMode = DefaultVoiceprintMode
	}
	cfg.VoiceprintEndpoint = strings.TrimSpace(cfg.VoiceprintEndpoint)
	cfg.VoiceprintModelID = strings.TrimSpace(cfg.VoiceprintModelID)
	cfg.StorageBackupDir = strings.TrimSpace(cfg.StorageBackupDir)

	cfg.RawEmbeddingProvider = cfg.EmbeddingProvider
	cfg.RawEmbeddingBaseURL = cfg.EmbeddingBaseURL
	cfg.RawEmbeddingAPIKey = cfg.EmbeddingAPIKey
	if cfg.EmbeddingEnabled() {
		effEmbAPIKey := cfg.EffectiveEmbeddingAPIKey()
		cfg.EmbeddingBaseURL = cfg.EffectiveEmbeddingBaseURL()
		cfg.EmbeddingAPIKey = effEmbAPIKey
	}

	cfg.RawCorrectionProvider = cfg.CorrectionProvider
	cfg.RawCorrectionBaseURL = cfg.CorrectionBaseURL
	cfg.RawCorrectionAPIKey = cfg.CorrectionAPIKey
	cfg.RawCorrectionModel = cfg.CorrectionModel

	effCorrAPIKey := cfg.EffectiveCorrectionAPIKey()
	cfg.CorrectionBaseURL = cfg.EffectiveCorrectionBaseURL()
	cfg.CorrectionAPIKey = effCorrAPIKey
	cfg.CorrectionModel = cfg.EffectiveCorrectionModel()
	if cfg.InboxDir == "" {
		cfg.InboxDir = filepath.Join(cfg.DataDir, "inbox")
	}
	if cfg.PlaudTokenFile == "" {
		cfg.PlaudTokenFile = cfg.DefaultPlaudTokenFile()
	}
}

func WriteFlagDefaults(w io.Writer) {
	cfg := defaultConfig()
	var ov flagOverrides
	fs := flag.NewFlagSet("heard", flag.ContinueOnError)
	fs.SetOutput(w)
	bindFlags(fs, &cfg, &ov)
	fs.PrintDefaults()
}

func bindFlags(fs *flag.FlagSet, cfg *Config, ov *flagOverrides) {
	fs.StringVar(&ov.configPath, "config", "", "Path to YAML config file (default: <data-dir>/config.yaml if present)")
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory for SQLite DB and archives")
	fs.StringVar(&cfg.Timezone, "timezone", cfg.Timezone, "IANA timezone or ±HH:MM offset (default: OS local timezone)")
	fs.StringVar(&cfg.InboxDir, "inbox-dir", cfg.InboxDir, "Inbox directory to watch for dropped audio files")
	fs.DurationVar(&cfg.InboxPollInterval, "inbox-poll-interval", cfg.InboxPollInterval, "Inbox polling interval")
	fs.StringVar(&cfg.AuthToken, "auth-token", cfg.AuthToken, "Bearer token required for API requests (auto-generated on loopback when unset)")
	fs.Int64Var(&cfg.MaxUploadBytes, "max-upload-bytes", cfg.MaxUploadBytes, "Maximum allowed HTTP upload and pull-sync file size in bytes")
	fs.StringVar(&cfg.LocalInferURL, "local-infer-url", cfg.LocalInferURL, "Optional heard-local-infer base URL (e.g. http://100.x.y.z:8090)")
	fs.StringVar(&cfg.LocalInferAPIKey, "local-infer-api-key", cfg.LocalInferAPIKey, "Optional Bearer API key for heard-local-infer")
	fs.DurationVar(&cfg.LocalInferMaxWindow, "local-infer-max-window", cfg.LocalInferMaxWindow, "Maximum single/dual-track ASR window duration for local_infer (default 10m)")
	fs.StringVar(&cfg.ASRProvider, "asr-provider", cfg.ASRProvider, "Optional ASR provider override (local_infer, openai_compat, deepgram, seed_asr, disabled)")
	fs.StringVar(&cfg.ASRBaseURL, "asr-base-url", cfg.ASRBaseURL, "Cloud ASR base URL")
	fs.StringVar(&cfg.ASRAPIKey, "asr-api-key", cfg.ASRAPIKey, "Cloud ASR API key")
	fs.StringVar(&cfg.ASRModel, "asr-model", cfg.ASRModel, "Cloud ASR model")
	fs.StringVar(&cfg.ASRLanguage, "asr-language", cfg.ASRLanguage, "ASR language code")
	fs.StringVar(&cfg.ASRResponseFormat, "asr-response-format", cfg.ASRResponseFormat, "Optional OpenAI-compatible ASR response_format override (verbose_json, diarized_json, json)")
	fs.DurationVar(&cfg.ASRTimeout, "asr-timeout", cfg.ASRTimeout, "Optional ASR request timeout override (e.g. 10m; 0 uses default 5m)")
	fs.StringVar(&cfg.ASRSeedAPIKey, "asr-seed-api-key", cfg.ASRSeedAPIKey, "Volcano Engine Seed-ASR 2.0 X-Api-Key")
	fs.StringVar(&cfg.ASRSeedResourceID, "asr-seed-resource-id", cfg.ASRSeedResourceID, "Optional Volcano Engine Seed-ASR X-Api-Resource-Id override (default volc.seedasr.auc)")
	fs.StringVar(&cfg.ASRSeedBaseURL, "asr-seed-base-url", cfg.ASRSeedBaseURL, "Optional Volcano Engine Seed-ASR base URL override")
	fs.DurationVar(&cfg.ASRSeedTimeout, "asr-seed-timeout", cfg.ASRSeedTimeout, "Optional Volcano Engine Seed-ASR job timeout override (e.g. 10m; 0 uses default 10m)")
	fs.StringVar(&cfg.EmbeddingProvider, "embedding-provider", cfg.EmbeddingProvider, "Cloud embedding provider (openai_compat or gemini; inherits llm.provider when omitted)")
	fs.StringVar(&cfg.EmbeddingBaseURL, "embedding-base-url", cfg.EmbeddingBaseURL, "Cloud embedding base URL (inherits llm.base_url when omitted and same provider)")
	fs.StringVar(&cfg.EmbeddingAPIKey, "embedding-api-key", cfg.EmbeddingAPIKey, "Cloud embedding API key (inherits llm.api_key when same provider and same origin)")
	fs.StringVar(&cfg.EmbeddingModel, "embedding-model", cfg.EmbeddingModel, "Cloud embedding model")
	fs.StringVar(&cfg.LLMProvider, "llm-provider", cfg.LLMProvider, "Cloud LLM provider (openai_compat or gemini; default openai_compat)")
	fs.StringVar(&cfg.LLMBaseURL, "llm-base-url", cfg.LLMBaseURL, "Cloud LLM base URL (optional for gemini; defaults to AI Studio)")
	fs.StringVar(&cfg.LLMAPIKey, "llm-api-key", cfg.LLMAPIKey, "Cloud LLM API key")
	fs.StringVar(&cfg.LLMModel, "llm-model", cfg.LLMModel, "Cloud LLM model")
	fs.StringVar(&cfg.LLMReasoningEffort, "llm-reasoning-effort", cfg.LLMReasoningEffort, "Optional LLM reasoning_effort (none, minimal, low, medium, high, xhigh, max, omit)")
	fs.StringVar(&ov.llmTemperature, "llm-temperature", "", "Optional LLM temperature (0..2, or \"omit\" to suppress sending temperature)")
	fs.StringVar(&ov.llmTopP, "llm-top-p", "", "Optional LLM top_p (0..1, or \"omit\" to suppress)")
	fs.IntVar(&ov.llmMaxCompletionTokens, "llm-max-completion-tokens", 0, "Optional LLM max_completion_tokens (0 omits)")
	fs.IntVar(&ov.llmMaxTokens, "llm-max-tokens", 0, "Optional legacy LLM max_tokens (mutually exclusive with max_completion_tokens; 0 omits)")
	fs.StringVar(&ov.llmSeed, "llm-seed", "", "Optional LLM integer seed (or \"omit\" to suppress)")
	fs.DurationVar(&cfg.LLMTimeout, "llm-timeout", cfg.LLMTimeout, "Optional LLM request timeout override (e.g. 5m; 0 uses default 3m)")
	fs.BoolVar(&ov.correctionEnabled, "correction-enabled", false, "Enable or disable LLM sparse transcript typo correction (defaults to true when llm is configured)")
	fs.StringVar(&cfg.CorrectionProvider, "correction-provider", cfg.CorrectionProvider, "Cloud LLM provider for transcript correction (openai_compat or gemini; inherits llm.provider when omitted)")
	fs.StringVar(&cfg.CorrectionBaseURL, "llm-correct-base-url", cfg.CorrectionBaseURL, "Cloud LLM base URL for transcript correction")
	fs.StringVar(&cfg.CorrectionAPIKey, "llm-correct-api-key", cfg.CorrectionAPIKey, "Cloud LLM API key for transcript correction")
	fs.StringVar(&cfg.CorrectionModel, "llm-correct-model", cfg.CorrectionModel, "Cloud LLM model for transcript correction")
	fs.StringVar(&cfg.CorrectionReasoningEffort, "llm-correct-reasoning-effort", cfg.CorrectionReasoningEffort, "Optional correction reasoning_effort override (inherits llm.reasoning_effort; \"omit\" clears)")
	fs.StringVar(&ov.corrTemperature, "llm-correct-temperature", "", "Optional correction temperature override (0..2 or \"omit\"; inherits llm.temperature)")
	fs.StringVar(&ov.corrTopP, "llm-correct-top-p", "", "Optional correction top_p override (0..1 or \"omit\"; inherits llm.top_p)")
	fs.IntVar(&ov.corrMaxCompletionTokens, "llm-correct-max-completion-tokens", 0, "Optional correction max_completion_tokens override (inherits llm.max_completion_tokens; 0 omits)")
	fs.IntVar(&ov.corrMaxTokens, "llm-correct-max-tokens", 0, "Optional legacy correction max_tokens override (inherits llm.max_tokens; 0 omits)")
	fs.StringVar(&ov.corrSeed, "llm-correct-seed", "", "Optional correction integer seed override (or \"omit\"; inherits llm.seed)")
	fs.DurationVar(&ov.corrTimeout, "llm-correct-timeout", 0, "Optional correction request timeout override (inherits llm.timeout; 0s uses default 3m)")
	fs.IntVar(&cfg.CorrectionMaxWindowTokens, "correction-max-window-tokens", cfg.CorrectionMaxWindowTokens, "Maximum estimated prompt tokens per LLM transcript correction window")
	fs.BoolVar(&cfg.CorrectionAudioGrounded, "correction-audio-grounded", cfg.CorrectionAudioGrounded, "Attach 4-minute 16kHz mono 32kbps MP3 audio windows to LLM transcript correction (requires multimodal model)")
	fs.StringVar(&cfg.CorrectionAudioMode, "correction-audio-mode", cfg.CorrectionAudioMode, "Audio-grounded correction trigger mode (auto: automatic on sessions, manual: only on Web rerun correction)")
	fs.IntVar(&cfg.PipelineWorkers, "pipeline-workers", cfg.PipelineWorkers, "Number of concurrent pipeline workers")
	fs.DurationVar(&cfg.PipelineLeaseTTL, "pipeline-lease-ttl", cfg.PipelineLeaseTTL, "Lease TTL for claimed pipeline jobs")
	fs.DurationVar(&cfg.PipelinePollInterval, "pipeline-poll-interval", cfg.PipelinePollInterval, "Pipeline job polling interval")
	fs.StringVar(&cfg.FFmpegBin, "ffmpeg-bin", cfg.FFmpegBin, "Path to ffmpeg binary")
	fs.DurationVar(&cfg.ShortEpisodeMaxDuration, "short-episode-max-duration", cfg.ShortEpisodeMaxDuration, "Maximum duration for lightweight short-episode summary without LLM (0 disables)")
	fs.StringVar(&cfg.ONNXBin, "onnx-bin", cfg.ONNXBin, "Optional path to local heard-onnx-helper binary (auto-probed when omitted)")
	fs.StringVar(&cfg.ONNXVADModel, "onnx-vad-model", cfg.ONNXVADModel, "Optional path to Silero VAD ONNX model file (auto-probed when omitted)")
	fs.StringVar(&cfg.ONNXSpeakerModel, "onnx-speaker-model", cfg.ONNXSpeakerModel, "Optional path to speaker embedding ONNX model file (auto-probed when omitted)")
	fs.IntVar(&cfg.ONNXThreads, "onnx-threads", cfg.ONNXThreads, "CPU intra-op threads passed to local heard-onnx-helper (default 1)")
	fs.StringVar(&cfg.VADMode, "vad-mode", cfg.VADMode, "Continuous audio VAD backend (auto, silero, ffmpeg, disabled)")
	fs.DurationVar(&cfg.VADMinDuration, "vad-min-duration", cfg.VADMinDuration, "Minimum mono recording duration to route through VAD slicing")
	fs.Float64Var(&cfg.VADSileroThreshold, "vad-silero-threshold", cfg.VADSileroThreshold, "Silero VAD speech probability threshold (0..1)")
	fs.DurationVar(&cfg.VADMinGap, "vad-min-gap", cfg.VADMinGap, "Minimum silence gap to split continuous audio into distinct episodes")
	fs.DurationVar(&cfg.VADMaxEpisodeDuration, "vad-max-episode-duration", cfg.VADMaxEpisodeDuration, "Maximum duration of a single sliced episode")
	fs.DurationVar(&cfg.VADMinSpeechDuration, "vad-min-speech-duration", cfg.VADMinSpeechDuration, "Minimum active speech duration required to keep an episode")
	fs.DurationVar(&cfg.VADPadding, "vad-padding", cfg.VADPadding, "Padding added around detected speech segments")
	fs.Float64Var(&cfg.VADFFmpegNoiseDB, "vad-ffmpeg-noise-db", cfg.VADFFmpegNoiseDB, "FFmpeg silencedetect noise floor in dB (-90..-5)")
	fs.StringVar(&ov.vadNearfieldSources, "vad-nearfield-filter-sources", "", "Comma-separated source_type list enabling server-side acoustic near-field filtering (e.g. offline_bean)")
	fs.Float64Var(&cfg.VADNearfieldAbsDB, "vad-nearfield-abs-db", cfg.VADNearfieldAbsDB, "Near-field anchor absolute p90 loudness floor in dBFS (-90..0)")
	fs.Float64Var(&cfg.VADNearfieldSNRDB, "vad-nearfield-snr-db", cfg.VADNearfieldSNRDB, "Near-field anchor minimum relative SNR above local p20 noise floor in dB (0..60)")
	fs.DurationVar(&cfg.VADNearfieldMinLoudDuration, "vad-nearfield-min-loud-duration", cfg.VADNearfieldMinLoudDuration, "Minimum sustained duration meeting dual threshold for near-field anchors")
	fs.DurationVar(&cfg.VADNearfieldWindow, "vad-nearfield-window", cfg.VADNearfieldWindow, "Half-width keep window around each near-field anchor")
	fs.DurationVar(&cfg.VADNearfieldNoiseWindow, "vad-nearfield-noise-window", cfg.VADNearfieldNoiseWindow, "Sliding window duration for local p20 noise floor estimation")
	fs.BoolVar(&cfg.PlaudEnabled, "plaud-enabled", cfg.PlaudEnabled, "Enable Plaud V2 incremental pull sync")
	fs.StringVar(&cfg.PlaudAPIBaseURL, "plaud-api-base", cfg.PlaudAPIBaseURL, "Plaud Developer API base URL")
	fs.StringVar(&cfg.PlaudReadAPIBaseURL, "plaud-read-api-base", cfg.PlaudReadAPIBaseURL, "Optional Plaud V2 read API base URL override")
	fs.StringVar(&cfg.PlaudRefreshURL, "plaud-refresh-url", cfg.PlaudRefreshURL, "Optional Plaud OAuth token refresh URL override")
	fs.StringVar(&cfg.PlaudTokenFile, "plaud-token-file", cfg.PlaudTokenFile, "Path to Plaud OAuth token JSON file (0600)")
	fs.StringVar(&cfg.PlaudClientID, "plaud-client-id", cfg.PlaudClientID, "Optional Plaud OAuth2 client_id for headless token refresh")
	fs.DurationVar(&cfg.PlaudPollInterval, "plaud-poll-interval", cfg.PlaudPollInterval, "Plaud pull sync polling interval")
	fs.BoolVar(&cfg.AnkerLarkEnabled, "anker-lark-enabled", cfg.AnkerLarkEnabled, "Enable Anker recording bean pull sync via lark-cli")
	fs.StringVar(&cfg.AnkerLarkBin, "anker-lark-bin", cfg.AnkerLarkBin, "Path to lark-cli binary")
	fs.StringVar(&cfg.AnkerLarkProfile, "anker-lark-profile", cfg.AnkerLarkProfile, "Optional lark-cli profile name")
	fs.StringVar(&cfg.AnkerLarkOwnerIDs, "anker-lark-owner-ids", cfg.AnkerLarkOwnerIDs, "Comma-separated Feishu owner IDs for minutes search")
	fs.StringVar(&cfg.AnkerLarkFilterMode, "anker-lark-filter-mode", cfg.AnkerLarkFilterMode, "Anker lark filter mode (anker, audio_only, all)")
	fs.DurationVar(&cfg.AnkerLarkPollInterval, "anker-lark-poll-interval", cfg.AnkerLarkPollInterval, "Anker lark pull sync polling interval")
	fs.DurationVar(&cfg.AnkerLarkCommandTimeout, "anker-lark-command-timeout", cfg.AnkerLarkCommandTimeout, "Per-command timeout for lark-cli and media HEAD requests")
	fs.StringVar(&cfg.VoiceprintMode, "voiceprint-mode", cfg.VoiceprintMode, "Voiceprint extractor mode (auto, cli, http, disabled)")
	fs.StringVar(&cfg.VoiceprintEndpoint, "voiceprint-endpoint", cfg.VoiceprintEndpoint, "Optional HTTP endpoint for voiceprint helper sidecar")
	fs.StringVar(&cfg.VoiceprintModelID, "voiceprint-model-id", cfg.VoiceprintModelID, "Optional override identifier for the active voiceprint ONNX model")
	fs.Float64Var(&cfg.VoiceprintHighThreshold, "voiceprint-high-threshold", cfg.VoiceprintHighThreshold, "High confidence cosine similarity threshold for voiceprint matching")
	fs.Float64Var(&cfg.VoiceprintLowThreshold, "voiceprint-low-threshold", cfg.VoiceprintLowThreshold, "Low confidence cosine similarity threshold for voiceprint matching")
	fs.Float64Var(&cfg.VoiceprintMargin, "voiceprint-margin", cfg.VoiceprintMargin, "Minimum cosine margin between top-1 and top-2 voiceprint candidates")
	fs.BoolVar(&cfg.VoiceprintAutoBindSelf, "voiceprint-auto-bind-self", cfg.VoiceprintAutoBindSelf, "Automatically pre-bind high-confidence self matches on single-track recordings")
	fs.IntVar(&cfg.VoiceprintMaxSamplesPerSpeaker, "voiceprint-max-samples-per-speaker", cfg.VoiceprintMaxSamplesPerSpeaker, "Maximum verified voiceprint embeddings retained per speaker per model")
	fs.DurationVar(&cfg.VoiceprintTimeout, "voiceprint-timeout", cfg.VoiceprintTimeout, "Timeout for each voiceprint extraction batch")
	fs.IntVar(&cfg.StoragePruneNoiseAfterDays, "storage-prune-noise-after-days", cfg.StoragePruneNoiseAfterDays, "Auto-prune archived audio for media_or_noise sessions older than N days (0 disables)")
	fs.IntVar(&cfg.StoragePruneDuplicatesAfterDays, "storage-prune-duplicates-after-days", cfg.StoragePruneDuplicatesAfterDays, "Auto-prune archived audio for folded duplicate sessions older than N days (0 disables)")
	fs.StringVar(&cfg.StorageBackupDir, "storage-backup-dir", cfg.StorageBackupDir, "Directory for SQLite VACUUM INTO hot backups (default: <data-dir>/backups)")
	fs.IntVar(&cfg.StorageBackupIntervalHours, "storage-backup-interval-hours", cfg.StorageBackupIntervalHours, "Scheduled SQLite hot backup interval in hours (0 disables scheduled backups)")
	fs.IntVar(&cfg.StorageBackupKeepCount, "storage-backup-keep-count", cfg.StorageBackupKeepCount, "Maximum number of rolling SQLite hot backup snapshots to keep (0 keeps all)")
}
