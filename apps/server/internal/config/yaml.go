package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const maxConfigFileBytes = 1 << 20 // 1 MiB

// Duration parses Go duration strings (e.g. "5m", "30s", "2s", "500ms") from YAML scalars.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node == nil {
		return nil
	}
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return fmt.Errorf("line %d: duration must be a string (e.g. \"5m\", \"30s\")", node.Line)
	}
	raw := strings.TrimSpace(node.Value)
	if raw == "" {
		return fmt.Errorf("line %d: duration must not be empty", node.Line)
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("line %d: invalid duration (expected Go duration string like \"5m\" or \"30s\")", node.Line)
	}
	if parsed < 0 {
		return fmt.Errorf("line %d: duration must not be negative", node.Line)
	}
	*d = Duration(parsed)
	return nil
}

type yamlOptionalFloat struct {
	OptionalFloat
}

func (f *yamlOptionalFloat) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		*f = yamlOptionalFloat{}
		return nil
	}
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: invalid optional float (expected number or \"omit\")", node.Line)
	}
	switch node.Tag {
	case "!!int", "!!float":
		v, err := strconv.ParseFloat(strings.TrimSpace(node.Value), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("line %d: invalid optional float (expected number or \"omit\")", node.Line)
		}
		*f = yamlOptionalFloat{OptionalFloat: OptionalFloat{Set: true, Value: v}}
		return nil
	case "!!str":
		switch strings.ToLower(strings.TrimSpace(node.Value)) {
		case "", "auto":
			*f = yamlOptionalFloat{}
			return nil
		case "omit", "none", "off", "default":
			*f = yamlOptionalFloat{OptionalFloat: OptionalFloat{Set: true, Omit: true}}
			return nil
		default:
			return fmt.Errorf("line %d: invalid optional float (expected number or \"omit\")", node.Line)
		}
	default:
		return fmt.Errorf("line %d: invalid optional float (expected number or \"omit\")", node.Line)
	}
}

type yamlOptionalInt struct {
	OptionalInt
}

func (n *yamlOptionalInt) UnmarshalYAML(node *yaml.Node) error {
	if node == nil || node.Tag == "!!null" {
		*n = yamlOptionalInt{}
		return nil
	}
	if node.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: invalid optional int (expected integer or \"omit\")", node.Line)
	}
	switch node.Tag {
	case "!!int":
		v, err := strconv.Atoi(strings.TrimSpace(node.Value))
		if err != nil {
			return fmt.Errorf("line %d: invalid optional int (expected integer or \"omit\")", node.Line)
		}
		*n = yamlOptionalInt{OptionalInt: OptionalInt{Set: true, Value: v}}
		return nil
	case "!!str":
		switch strings.ToLower(strings.TrimSpace(node.Value)) {
		case "", "auto":
			*n = yamlOptionalInt{}
			return nil
		case "omit", "none", "off", "default":
			*n = yamlOptionalInt{OptionalInt: OptionalInt{Set: true, Omit: true}}
			return nil
		default:
			return fmt.Errorf("line %d: invalid optional int (expected integer or \"omit\")", node.Line)
		}
	default:
		return fmt.Errorf("line %d: invalid optional int (expected integer or \"omit\")", node.Line)
	}
}

type fileConfig struct {
	Server     *serverFileConfig     `yaml:"server"`
	LocalInfer *localInferFileConfig `yaml:"local_infer"`
	Inbox      *inboxFileConfig      `yaml:"inbox"`
	ASR        *asrFileConfig        `yaml:"asr"`
	Embedding  *embeddingFileConfig  `yaml:"embedding"`
	LLM        *llmFileConfig        `yaml:"llm"`
	Correction *correctionFileConfig `yaml:"correction"`
	Pipeline   *pipelineFileConfig   `yaml:"pipeline"`
	ONNX       *onnxFileConfig       `yaml:"onnx"`
	VAD        *vadFileConfig        `yaml:"vad"`
	Voiceprint *voiceprintFileConfig `yaml:"voiceprint"`
	PullSync   *pullSyncFileConfig   `yaml:"pullsync"`
	Storage    *storageFileConfig    `yaml:"storage"`
}

type serverFileConfig struct {
	ListenAddr     *string `yaml:"listen_addr"`
	DataDir        *string `yaml:"data_dir"`
	Timezone       *string `yaml:"timezone"`
	AuthToken      *string `yaml:"auth_token"`
	MaxUploadBytes *int64  `yaml:"max_upload_bytes"`
}

type localInferFileConfig struct {
	URL       *string   `yaml:"url"`
	APIKey    *string   `yaml:"api_key"`
	MaxWindow *Duration `yaml:"max_window"`
}

type inboxFileConfig struct {
	Dir          *string   `yaml:"dir"`
	PollInterval *Duration `yaml:"poll_interval"`
}

type asrFileConfig struct {
	Provider       *string   `yaml:"provider"`
	BaseURL        *string   `yaml:"base_url"`
	APIKey         *string   `yaml:"api_key"`
	Model          *string   `yaml:"model"`
	Language       *string   `yaml:"language"`
	ResponseFormat *string   `yaml:"response_format"`
	Timeout        *Duration `yaml:"timeout"`
	SeedAPIKey     *string   `yaml:"seed_api_key"`
	SeedResourceID *string   `yaml:"seed_resource_id"`
	SeedBaseURL    *string   `yaml:"seed_base_url"`
	SeedTimeout    *Duration `yaml:"seed_timeout"`
}

type embeddingFileConfig struct {
	Provider *string `yaml:"provider"`
	BaseURL  *string `yaml:"base_url"`
	APIKey   *string `yaml:"api_key"`
	Model    *string `yaml:"model"`
}

type llmFileConfig struct {
	Provider            *string            `yaml:"provider"`
	BaseURL             *string            `yaml:"base_url"`
	APIKey              *string            `yaml:"api_key"`
	Model               *string            `yaml:"model"`
	ReasoningEffort     *string            `yaml:"reasoning_effort"`
	Temperature         *yamlOptionalFloat `yaml:"temperature"`
	TopP                *yamlOptionalFloat `yaml:"top_p"`
	MaxCompletionTokens *int               `yaml:"max_completion_tokens"`
	MaxTokens           *int               `yaml:"max_tokens"`
	Seed                *yamlOptionalInt   `yaml:"seed"`
	Timeout             *Duration          `yaml:"timeout"`
}

type correctionFileConfig struct {
	Enabled             *bool              `yaml:"enabled"`
	Provider            *string            `yaml:"provider"`
	BaseURL             *string            `yaml:"base_url"`
	APIKey              *string            `yaml:"api_key"`
	Model               *string            `yaml:"model"`
	ReasoningEffort     *string            `yaml:"reasoning_effort"`
	Temperature         *yamlOptionalFloat `yaml:"temperature"`
	TopP                *yamlOptionalFloat `yaml:"top_p"`
	MaxCompletionTokens *int               `yaml:"max_completion_tokens"`
	MaxTokens           *int               `yaml:"max_tokens"`
	Seed                *yamlOptionalInt   `yaml:"seed"`
	Timeout             *Duration          `yaml:"timeout"`
	MaxWindowTokens     *int               `yaml:"max_window_tokens"`
	AudioGrounded       *bool              `yaml:"audio_grounded"`
	AudioMode           *string            `yaml:"audio_mode"`
}

type pipelineFileConfig struct {
	Workers                 *int      `yaml:"workers"`
	LeaseTTL                *Duration `yaml:"lease_ttl"`
	PollInterval            *Duration `yaml:"poll_interval"`
	FFmpegBin               *string   `yaml:"ffmpeg_bin"`
	ShortEpisodeMaxDuration *Duration `yaml:"short_episode_max_duration"`
}

type onnxFileConfig struct {
	Bin          *string `yaml:"bin"`
	VADModel     *string `yaml:"vad_model"`
	SpeakerModel *string `yaml:"speaker_model"`
	Threads      *int    `yaml:"threads"`
}

type vadSourceOverrideFileConfig struct {
	MinGap             *Duration `yaml:"min_gap"`
	MaxEpisodeDuration *Duration `yaml:"max_episode_duration"`
	MinSpeechDuration  *Duration `yaml:"min_speech_duration"`
}

type vadFileConfig struct {
	Mode                     *string                                `yaml:"mode"`
	MinDuration              *Duration                              `yaml:"min_duration"`
	SileroThreshold          *float64                               `yaml:"silero_threshold"`
	MinGap                   *Duration                              `yaml:"min_gap"`
	MaxEpisodeDuration       *Duration                              `yaml:"max_episode_duration"`
	MinSpeechDuration        *Duration                              `yaml:"min_speech_duration"`
	Padding                  *Duration                              `yaml:"padding"`
	FFmpegNoiseDB            *float64                               `yaml:"ffmpeg_noise_db"`
	NearfieldFilterSources   *[]string                              `yaml:"nearfield_filter_sources"`
	NearfieldAbsDB           *float64                               `yaml:"nearfield_abs_db"`
	NearfieldSNRDB           *float64                               `yaml:"nearfield_snr_db"`
	NearfieldMinLoudDuration *Duration                              `yaml:"nearfield_min_loud_duration"`
	NearfieldWindow          *Duration                              `yaml:"nearfield_window"`
	NearfieldNoiseWindow     *Duration                              `yaml:"nearfield_noise_window"`
	SourceOverrides          map[string]vadSourceOverrideFileConfig `yaml:"source_overrides"`
}

type voiceprintFileConfig struct {
	Mode                 *string   `yaml:"mode"`
	Endpoint             *string   `yaml:"endpoint"`
	ModelID              *string   `yaml:"model_id"`
	HighThreshold        *float64  `yaml:"high_threshold"`
	LowThreshold         *float64  `yaml:"low_threshold"`
	Margin               *float64  `yaml:"margin"`
	AutoBindSelf         *bool     `yaml:"auto_bind_self"`
	MaxSamplesPerSpeaker *int      `yaml:"max_samples_per_speaker"`
	Timeout              *Duration `yaml:"timeout"`
}

type pullSyncFileConfig struct {
	Plaud     *plaudFileConfig     `yaml:"plaud"`
	AnkerLark *ankerLarkFileConfig `yaml:"anker_lark"`
}

type plaudFileConfig struct {
	Enabled      *bool     `yaml:"enabled"`
	APIBaseURL   *string   `yaml:"api_base"`
	ReadAPIBase  *string   `yaml:"read_api_base"`
	RefreshURL   *string   `yaml:"refresh_url"`
	TokenFile    *string   `yaml:"token_file"`
	ClientID     *string   `yaml:"client_id"`
	PollInterval *Duration `yaml:"poll_interval"`
}

type ankerLarkFileConfig struct {
	Enabled        *bool     `yaml:"enabled"`
	Bin            *string   `yaml:"bin"`
	Profile        *string   `yaml:"profile"`
	OwnerIDs       *string   `yaml:"owner_ids"`
	FilterMode     *string   `yaml:"filter_mode"`
	PollInterval   *Duration `yaml:"poll_interval"`
	CommandTimeout *Duration `yaml:"command_timeout"`
}

type storageFileConfig struct {
	PruneNoiseAfterDays      *int    `yaml:"prune_noise_after_days"`
	PruneDuplicatesAfterDays *int    `yaml:"prune_duplicates_after_days"`
	BackupDir                *string `yaml:"backup_dir"`
	BackupIntervalHours      *int    `yaml:"backup_interval_hours"`
	BackupKeepCount          *int    `yaml:"backup_keep_count"`
}

func (f *fileConfig) hasSecrets() bool {
	if f == nil {
		return false
	}
	if f.Server != nil && nonEmptyStringPtr(f.Server.AuthToken) {
		return true
	}
	if f.LocalInfer != nil && nonEmptyStringPtr(f.LocalInfer.APIKey) {
		return true
	}
	if f.ASR != nil && (nonEmptyStringPtr(f.ASR.APIKey) || nonEmptyStringPtr(f.ASR.SeedAPIKey)) {
		return true
	}
	if f.Embedding != nil && nonEmptyStringPtr(f.Embedding.APIKey) {
		return true
	}
	if f.LLM != nil && nonEmptyStringPtr(f.LLM.APIKey) {
		return true
	}
	if f.Correction != nil && nonEmptyStringPtr(f.Correction.APIKey) {
		return true
	}
	return false
}

func nonEmptyStringPtr(p *string) bool {
	return p != nil && strings.TrimSpace(*p) != ""
}

func (f *fileConfig) apply(cfg *Config) {
	if f == nil {
		return
	}
	if s := f.Server; s != nil {
		applyString(&cfg.ListenAddr, s.ListenAddr)
		if s.DataDir != nil {
			cfg.DataDir = strings.TrimSpace(*s.DataDir)
			cfg.DataDirExplicit = true
		}
		applyString(&cfg.Timezone, s.Timezone)
		applyString(&cfg.AuthToken, s.AuthToken)
		applyValue(&cfg.MaxUploadBytes, s.MaxUploadBytes)
	}
	if li := f.LocalInfer; li != nil {
		if li.URL != nil {
			cfg.LocalInferURL = strings.TrimSpace(*li.URL)
			if cfg.LocalInferURL != "" {
				cfg.setFieldSource("local_infer.url", "yaml")
			}
		}
		if li.APIKey != nil {
			cfg.LocalInferAPIKey = strings.TrimSpace(*li.APIKey)
			if cfg.LocalInferAPIKey != "" {
				cfg.setFieldSource("local_infer.api_key", "yaml")
			}
		}
		applyDuration(&cfg.LocalInferMaxWindow, li.MaxWindow)
	}
	if in := f.Inbox; in != nil {
		applyString(&cfg.InboxDir, in.Dir)
		applyDuration(&cfg.InboxPollInterval, in.PollInterval)
	}
	if a := f.ASR; a != nil {
		if a.Provider != nil {
			cfg.ASRProvider = strings.TrimSpace(*a.Provider)
			if cfg.ASRProvider != "" {
				cfg.setFieldSource("asr_mode", "yaml")
			}
		}
		applyString(&cfg.ASRBaseURL, a.BaseURL)
		applyString(&cfg.ASRAPIKey, a.APIKey)
		applyString(&cfg.ASRModel, a.Model)
		applyString(&cfg.ASRLanguage, a.Language)
		applyString(&cfg.ASRResponseFormat, a.ResponseFormat)
		applyDuration(&cfg.ASRTimeout, a.Timeout)
		if a.SeedAPIKey != nil {
			cfg.ASRSeedAPIKey = strings.TrimSpace(*a.SeedAPIKey)
			if cfg.ASRSeedAPIKey != "" {
				cfg.setFieldSource("seed_asr.api_key", "yaml")
			}
		}
		if a.SeedResourceID != nil {
			cfg.ASRSeedResourceID = strings.TrimSpace(*a.SeedResourceID)
			if cfg.ASRSeedResourceID != "" {
				cfg.setFieldSource("seed_asr.resource_id", "yaml")
			}
		}
		if a.SeedBaseURL != nil {
			cfg.ASRSeedBaseURL = strings.TrimSpace(*a.SeedBaseURL)
			if cfg.ASRSeedBaseURL != "" {
				cfg.setFieldSource("seed_asr.base_url", "yaml")
			}
		}
		applyDuration(&cfg.ASRSeedTimeout, a.SeedTimeout)
	}
	if e := f.Embedding; e != nil {
		applyString(&cfg.EmbeddingProvider, e.Provider)
		applyString(&cfg.EmbeddingBaseURL, e.BaseURL)
		applyString(&cfg.EmbeddingAPIKey, e.APIKey)
		applyString(&cfg.EmbeddingModel, e.Model)
	}
	if l := f.LLM; l != nil {
		if l.Provider != nil {
			cfg.LLMProvider = strings.TrimSpace(*l.Provider)
			if cfg.LLMProvider != "" {
				cfg.setFieldSource("llm.provider", "yaml")
			}
		}
		if l.BaseURL != nil {
			cfg.LLMBaseURL = strings.TrimSpace(*l.BaseURL)
			if cfg.LLMBaseURL != "" {
				cfg.setFieldSource("llm.base_url", "yaml")
			}
		}
		if l.APIKey != nil {
			cfg.LLMAPIKey = strings.TrimSpace(*l.APIKey)
			if cfg.LLMAPIKey != "" {
				cfg.setFieldSource("llm.api_key", "yaml")
			}
		}
		if l.Model != nil {
			cfg.LLMModel = strings.TrimSpace(*l.Model)
			if cfg.LLMModel != "" {
				cfg.setFieldSource("llm.model", "yaml")
			}
		}
		if l.ReasoningEffort != nil {
			cfg.LLMReasoningEffort = strings.TrimSpace(*l.ReasoningEffort)
			if cfg.LLMReasoningEffort != "" {
				cfg.setFieldSource("llm.reasoning_effort", "yaml")
			}
		}
		applyOptionalFloat(&cfg.LLMTemperature, l.Temperature)
		applyOptionalFloat(&cfg.LLMTopP, l.TopP)
		applyIntPtr(&cfg.LLMMaxCompletionTokens, l.MaxCompletionTokens)
		applyIntPtr(&cfg.LLMMaxTokens, l.MaxTokens)
		applyOptionalInt(&cfg.LLMSeed, l.Seed)
		applyDuration(&cfg.LLMTimeout, l.Timeout)
	}
	if c := f.Correction; c != nil {
		if c.Enabled != nil {
			cfg.CorrectionEnabled = new(*c.Enabled)
			cfg.setFieldSource("correction.enabled", "yaml")
		}
		if c.Provider != nil {
			cfg.CorrectionProvider = strings.TrimSpace(*c.Provider)
			if cfg.CorrectionProvider != "" {
				cfg.setFieldSource("correction.provider", "yaml")
			}
		}
		if c.BaseURL != nil {
			cfg.CorrectionBaseURL = strings.TrimSpace(*c.BaseURL)
			if cfg.CorrectionBaseURL != "" {
				cfg.setFieldSource("correction.base_url", "yaml")
			}
		}
		if c.APIKey != nil {
			cfg.CorrectionAPIKey = strings.TrimSpace(*c.APIKey)
			if cfg.CorrectionAPIKey != "" {
				cfg.setFieldSource("correction.api_key", "yaml")
			}
		}
		if c.Model != nil {
			cfg.CorrectionModel = strings.TrimSpace(*c.Model)
			if cfg.CorrectionModel != "" {
				cfg.setFieldSource("correction.model", "yaml")
			}
		}
		if c.ReasoningEffort != nil {
			cfg.CorrectionReasoningEffort = strings.TrimSpace(*c.ReasoningEffort)
			if cfg.CorrectionReasoningEffort != "" {
				cfg.setFieldSource("correction.reasoning_effort", "yaml")
			}
		}
		applyOptionalFloat(&cfg.CorrectionTemperature, c.Temperature)
		applyOptionalFloat(&cfg.CorrectionTopP, c.TopP)
		applyIntPtr(&cfg.CorrectionMaxCompletionTokens, c.MaxCompletionTokens)
		applyIntPtr(&cfg.CorrectionMaxTokens, c.MaxTokens)
		applyOptionalInt(&cfg.CorrectionSeed, c.Seed)
		applyDurationPtr(&cfg.CorrectionTimeout, c.Timeout)
		applyValue(&cfg.CorrectionMaxWindowTokens, c.MaxWindowTokens)
		if c.AudioGrounded != nil {
			cfg.CorrectionAudioGrounded = *c.AudioGrounded
			cfg.setFieldSource("correction.audio_grounded", "yaml")
		}
		if c.AudioMode != nil {
			cfg.CorrectionAudioMode = strings.TrimSpace(*c.AudioMode)
			if cfg.CorrectionAudioMode != "" {
				cfg.setFieldSource("correction.audio_mode", "yaml")
			}
		}
	}
	if p := f.Pipeline; p != nil {
		applyValue(&cfg.PipelineWorkers, p.Workers)
		applyDuration(&cfg.PipelineLeaseTTL, p.LeaseTTL)
		applyDuration(&cfg.PipelinePollInterval, p.PollInterval)
		applyString(&cfg.FFmpegBin, p.FFmpegBin)
		applyDuration(&cfg.ShortEpisodeMaxDuration, p.ShortEpisodeMaxDuration)
	}
	if o := f.ONNX; o != nil {
		applyString(&cfg.ONNXBin, o.Bin)
		applyString(&cfg.ONNXVADModel, o.VADModel)
		applyString(&cfg.ONNXSpeakerModel, o.SpeakerModel)
		applyValue(&cfg.ONNXThreads, o.Threads)
	}
	if v := f.VAD; v != nil {
		applyString(&cfg.VADMode, v.Mode)
		applyDuration(&cfg.VADMinDuration, v.MinDuration)
		applyValue(&cfg.VADSileroThreshold, v.SileroThreshold)
		applyDuration(&cfg.VADMinGap, v.MinGap)
		applyDuration(&cfg.VADMaxEpisodeDuration, v.MaxEpisodeDuration)
		applyDuration(&cfg.VADMinSpeechDuration, v.MinSpeechDuration)
		applyDuration(&cfg.VADPadding, v.Padding)
		applyValue(&cfg.VADFFmpegNoiseDB, v.FFmpegNoiseDB)
		if v.NearfieldFilterSources != nil {
			cfg.VADNearfieldFilterSources = NormalizeSourceTypeList(*v.NearfieldFilterSources)
		}
		applyValue(&cfg.VADNearfieldAbsDB, v.NearfieldAbsDB)
		applyValue(&cfg.VADNearfieldSNRDB, v.NearfieldSNRDB)
		applyDuration(&cfg.VADNearfieldMinLoudDuration, v.NearfieldMinLoudDuration)
		applyDuration(&cfg.VADNearfieldWindow, v.NearfieldWindow)
		applyDuration(&cfg.VADNearfieldNoiseWindow, v.NearfieldNoiseWindow)
		if len(v.SourceOverrides) > 0 {
			if cfg.VADSourceOverrides == nil {
				cfg.VADSourceOverrides = make(map[string]VADSourceOverride, len(v.SourceOverrides))
			}
			for rawKey, srcOv := range v.SourceOverrides {
				key := strings.ToLower(strings.TrimSpace(rawKey))
				merged := cfg.VADSourceOverrides[key]
				applyDurationPtr(&merged.MinGap, srcOv.MinGap)
				applyDurationPtr(&merged.MaxEpisodeDuration, srcOv.MaxEpisodeDuration)
				applyDurationPtr(&merged.MinSpeechDuration, srcOv.MinSpeechDuration)
				cfg.VADSourceOverrides[key] = merged
			}
		}
	}
	if vp := f.Voiceprint; vp != nil {
		applyString(&cfg.VoiceprintMode, vp.Mode)
		applyString(&cfg.VoiceprintEndpoint, vp.Endpoint)
		applyString(&cfg.VoiceprintModelID, vp.ModelID)
		applyValue(&cfg.VoiceprintHighThreshold, vp.HighThreshold)
		applyValue(&cfg.VoiceprintLowThreshold, vp.LowThreshold)
		applyValue(&cfg.VoiceprintMargin, vp.Margin)
		applyValue(&cfg.VoiceprintAutoBindSelf, vp.AutoBindSelf)
		applyValue(&cfg.VoiceprintMaxSamplesPerSpeaker, vp.MaxSamplesPerSpeaker)
		applyDuration(&cfg.VoiceprintTimeout, vp.Timeout)
	}
	if ps := f.PullSync; ps != nil {
		if pl := ps.Plaud; pl != nil {
			applyValue(&cfg.PlaudEnabled, pl.Enabled)
			applyString(&cfg.PlaudAPIBaseURL, pl.APIBaseURL)
			applyString(&cfg.PlaudReadAPIBaseURL, pl.ReadAPIBase)
			applyString(&cfg.PlaudRefreshURL, pl.RefreshURL)
			applyString(&cfg.PlaudTokenFile, pl.TokenFile)
			applyString(&cfg.PlaudClientID, pl.ClientID)
			applyDuration(&cfg.PlaudPollInterval, pl.PollInterval)
		}
		if al := ps.AnkerLark; al != nil {
			applyValue(&cfg.AnkerLarkEnabled, al.Enabled)
			applyString(&cfg.AnkerLarkBin, al.Bin)
			applyString(&cfg.AnkerLarkProfile, al.Profile)
			applyString(&cfg.AnkerLarkOwnerIDs, al.OwnerIDs)
			applyString(&cfg.AnkerLarkFilterMode, al.FilterMode)
			applyDuration(&cfg.AnkerLarkPollInterval, al.PollInterval)
			applyDuration(&cfg.AnkerLarkCommandTimeout, al.CommandTimeout)
		}
	}
	if st := f.Storage; st != nil {
		applyValue(&cfg.StoragePruneNoiseAfterDays, st.PruneNoiseAfterDays)
		applyValue(&cfg.StoragePruneDuplicatesAfterDays, st.PruneDuplicatesAfterDays)
		applyString(&cfg.StorageBackupDir, st.BackupDir)
		applyValue(&cfg.StorageBackupIntervalHours, st.BackupIntervalHours)
		applyValue(&cfg.StorageBackupKeepCount, st.BackupKeepCount)
	}
}

func applyString(dst, src *string) {
	if src != nil {
		*dst = strings.TrimSpace(*src)
	}
}

func applyValue[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

func applyDuration(dst *time.Duration, src *Duration) {
	if src != nil {
		*dst = time.Duration(*src)
	}
}

func applyDurationPtr(dst **time.Duration, src *Duration) {
	if src != nil {
		*dst = new(time.Duration(*src))
	}
}

func applyIntPtr(dst **int, src *int) {
	if src != nil {
		*dst = new(*src)
	}
}

func applyOptionalFloat(dst *OptionalFloat, src *yamlOptionalFloat) {
	if src != nil && src.Set {
		*dst = src.OptionalFloat
	}
}

func applyOptionalInt(dst *OptionalInt, src *yamlOptionalInt) {
	if src != nil && src.Set {
		*dst = src.OptionalInt
	}
}

func loadFileConfig(path string) (fileConfig, os.FileMode, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return fileConfig{}, 0, fmt.Errorf("stat config file %q: %w", path, err)
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return fileConfig{}, 0, fmt.Errorf("config file %q must be a regular file, not a symlink", path)
	}
	if !lfi.Mode().IsRegular() {
		return fileConfig{}, 0, fmt.Errorf("config file %q must be a regular file", path)
	}

	f, err := os.Open(path)
	if err != nil {
		return fileConfig{}, 0, fmt.Errorf("open config file %q: %w", path, err)
	}
	defer f.Close()

	ffi, err := f.Stat()
	if err != nil {
		return fileConfig{}, 0, fmt.Errorf("stat config file %q: %w", path, err)
	}
	if !os.SameFile(lfi, ffi) || !ffi.Mode().IsRegular() {
		return fileConfig{}, 0, fmt.Errorf("config file %q must be a regular file", path)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxConfigFileBytes+1))
	if err != nil {
		return fileConfig{}, 0, fmt.Errorf("read config file %q: %w", path, err)
	}
	if len(data) > maxConfigFileBytes {
		return fileConfig{}, 0, fmt.Errorf("config file %q exceeds maximum size of %d bytes", path, maxConfigFileBytes)
	}

	var fc fileConfig
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&fc); err != nil {
		if errors.Is(err, io.EOF) {
			return fileConfig{}, ffi.Mode().Perm(), nil
		}
		return fileConfig{}, 0, fmt.Errorf("parse config file %q: %w", path, sanitizeYAMLError(err))
	}

	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return fileConfig{}, 0, fmt.Errorf("parse config file %q: %w", path, sanitizeYAMLError(err))
		}
		return fileConfig{}, 0, fmt.Errorf("parse config file %q: multiple YAML documents are not supported", path)
	}

	return fc, ffi.Mode().Perm(), nil
}

func hasInsecureSecretPermissions(fc *fileConfig, perm os.FileMode) bool {
	return runtime.GOOS != "windows" && fc.hasSecrets() && perm&0o077 != 0
}

func sanitizeYAMLError(err error) error {
	if err == nil {
		return nil
	}
	if te, ok := errors.AsType[*yaml.TypeError](err); ok {
		cleaned := make([]string, 0, len(te.Errors))
		for _, item := range te.Errors {
			cleaned = append(cleaned, formatSafeYAMLError(item))
		}
		return errors.New(strings.Join(cleaned, "; "))
	}
	return errors.New(formatSafeYAMLError(err.Error()))
}

func formatSafeYAMLError(msg string) string {
	category := classifyYAMLError(msg)
	if line, ok := extractYAMLLine(msg); ok {
		return fmt.Sprintf("line %d: %s", line, category)
	}
	return category
}

func classifyYAMLError(msg string) string {
	switch {
	case strings.Contains(msg, "not found in type "):
		return "unknown configuration field"
	case strings.Contains(msg, "already set in type "), strings.Contains(msg, "already defined"):
		return "duplicate configuration field"
	case strings.Contains(msg, "duration must be a string"):
		return "duration must be a string (e.g. \"5m\", \"30s\")"
	case strings.Contains(msg, "duration must not be empty"):
		return "duration must not be empty"
	case strings.Contains(msg, "invalid duration"):
		return "invalid duration (expected Go duration string like \"5m\" or \"30s\")"
	case strings.Contains(msg, "duration must not be negative"):
		return "duration must not be negative"
	case strings.Contains(msg, "invalid optional float"):
		return "invalid numeric option (expected number or \"omit\")"
	case strings.Contains(msg, "invalid optional int"):
		return "invalid integer option (expected integer or \"omit\")"
	case strings.Contains(msg, "unknown anchor"):
		return "unknown YAML anchor"
	case strings.Contains(msg, "cannot unmarshal"):
		return "invalid configuration value type"
	default:
		return "invalid YAML syntax or type"
	}
}

func extractYAMLLine(msg string) (int, bool) {
	_, rest, ok := strings.Cut(msg, "line ")
	if !ok {
		return 0, false
	}
	digits, _, ok := strings.Cut(rest, ":")
	if !ok || digits == "" {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}
