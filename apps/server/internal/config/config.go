package config

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultListenAddr                = "127.0.0.1:8080"
	DefaultDataDir                   = "./data"
	DefaultInboxPollInterval         = 2 * time.Second
	DefaultMaxUploadBytes            = int64(512 << 20)
	DefaultASRLanguage               = "zh"
	DefaultPipelineWorkers           = 1
	DefaultPipelineLeaseTTL          = 5 * time.Minute
	MinPipelineLeaseTTL              = 10 * time.Millisecond
	DefaultPipelinePollInterval      = 2 * time.Second
	DefaultFFmpegBin                 = "ffmpeg"
	DefaultCorrectionMaxWindowTokens = 32000
	DefaultVADMode                   = "auto"
	DefaultVADMinDuration            = 20 * time.Minute
	DefaultVADSileroThreshold        = 0.5
	DefaultVADMinGap                 = 3 * time.Minute
	DefaultVADMaxEpisodeDuration     = 45 * time.Minute
	DefaultVADTrimSilenceGap         = 20 * time.Second
	DefaultVADMinSpeechDuration      = 2 * time.Second
	DefaultVADPadding                = 500 * time.Millisecond
	DefaultVADFFmpegNoiseDB          = -35.0
	DefaultShortEpisodeMaxDuration   = 60 * time.Second
	DefaultPlaudAPIBaseURL           = "https://platform.plaud.ai/developer/api"
	DefaultPlaudPollInterval         = 5 * time.Minute
	DefaultPlaudMaxFileBytes         = int64(512 << 20)
	DefaultAnkerLarkBin              = "lark-cli"
	DefaultAnkerLarkOwnerIDs         = "me"
	DefaultAnkerLarkFilterMode       = "anker"
	DefaultAnkerLarkPollInterval     = 5 * time.Minute
	DefaultAnkerLarkCommandTimeout      = 30 * time.Second
	DefaultAnkerLarkMaxFileBytes        = int64(512 << 20)
	MaxAnkerLarkFileBytes               = int64(512 << 20)
	DefaultVoiceprintMode               = "disabled"
	DefaultVoiceprintHighThreshold      = 0.72
	DefaultVoiceprintLowThreshold       = 0.55
	DefaultVoiceprintMargin             = 0.08
	DefaultVoiceprintAutoBindSelf       = true
	DefaultVoiceprintMaxSamplesPerSpk   = 20
	DefaultVoiceprintTimeout            = 2 * time.Minute
)

type Config struct {
	ListenAddr        string
	DataDir           string
	InboxDir          string
	InboxPollInterval time.Duration
	AuthToken         string
	MaxUploadBytes    int64

	ASRProvider               string
	ASRBaseURL                string
	ASRAPIKey                 string
	ASRModel                  string
	ASRLanguage               string
	EmbeddingBaseURL          string
	EmbeddingAPIKey           string
	EmbeddingModel            string
	LLMBaseURL                string
	LLMAPIKey                 string
	LLMModel                  string
	CorrectionEnabled         bool
	CorrectionBaseURL         string
	CorrectionAPIKey          string
	CorrectionModel           string
	CorrectionMaxWindowTokens int
	PipelineWorkers           int
	PipelineLeaseTTL          time.Duration
	PipelinePollInterval      time.Duration
	FFmpegBin                 string
	ShortEpisodeMaxDuration   time.Duration

	VADMode               string
	VADMinDuration        time.Duration
	VADSileroBin          string
	VADSileroModel        string
	VADSileroThreshold    float64
	VADMinGap             time.Duration
	VADMaxEpisodeDuration time.Duration
	VADTrimSilenceGap     time.Duration
	VADMinSpeechDuration  time.Duration
	VADPadding            time.Duration
	VADFFmpegNoiseDB      float64

	PlaudEnabled            bool
	PlaudAPIBaseURL         string
	PlaudReadAPIBaseURL     string
	PlaudRefreshURL         string
	PlaudTokenFile          string
	PlaudClientID           string
	PlaudPollInterval       time.Duration
	PlaudMaxFileBytes       int64
	AnkerLarkEnabled        bool
	AnkerLarkBin            string
	AnkerLarkProfile        string
	AnkerLarkOwnerIDs       string
	AnkerLarkFilterMode     string
	AnkerLarkPollInterval   time.Duration
	AnkerLarkCommandTimeout time.Duration
	AnkerLarkMaxFileBytes   int64

	VoiceprintEnabled              bool
	VoiceprintMode                 string
	VoiceprintBin                  string
	VoiceprintEndpoint             string
	VoiceprintModelID              string
	VoiceprintModelPath            string
	VoiceprintVADModelPath         string
	VoiceprintHighThreshold        float64
	VoiceprintLowThreshold         float64
	VoiceprintMargin               float64
	VoiceprintAutoBindSelf         bool
	VoiceprintMaxSamplesPerSpeaker int
	VoiceprintTimeout              time.Duration

	ConfigFile                    string
	ConfigFilePerm                os.FileMode
	ConfigFilePermissionsInsecure bool
}

func (c Config) DBPath() string {
	return filepath.Join(c.DataDir, "heard.db")
}

func (c Config) ArchiveDir() string {
	return filepath.Join(c.DataDir, "archive")
}

func (c Config) DefaultPlaudTokenFile() string {
	return filepath.Join(c.DataDir, "plaud-tokens.json")
}

func (c Config) PipelineEnabled() bool {
	p := strings.ToLower(strings.TrimSpace(c.ASRProvider))
	return p != "" && p != "disabled"
}

func (c Config) VADEnabled() bool {
	return strings.ToLower(strings.TrimSpace(c.VADMode)) != "disabled"
}

func (c Config) EmbeddingEnabled() bool {
	return strings.TrimSpace(c.EmbeddingBaseURL) != "" ||
		strings.TrimSpace(c.EmbeddingAPIKey) != "" ||
		strings.TrimSpace(c.EmbeddingModel) != ""
}

func (c Config) LLMEnabled() bool {
	return strings.TrimSpace(c.LLMBaseURL) != "" ||
		strings.TrimSpace(c.LLMAPIKey) != "" ||
		strings.TrimSpace(c.LLMModel) != ""
}

func (c Config) EffectiveCorrectionBaseURL() string {
	return cmp.Or(strings.TrimSpace(c.CorrectionBaseURL), strings.TrimSpace(c.LLMBaseURL))
}

func (c Config) EffectiveCorrectionAPIKey() string {
	if key := strings.TrimSpace(c.CorrectionAPIKey); key != "" {
		return key
	}
	corrURL := strings.TrimSpace(c.CorrectionBaseURL)
	if corrURL == "" || sameURLOrigin(corrURL, c.LLMBaseURL) {
		return strings.TrimSpace(c.LLMAPIKey)
	}
	return ""
}

func (c Config) EffectiveCorrectionModel() string {
	return cmp.Or(strings.TrimSpace(c.CorrectionModel), strings.TrimSpace(c.LLMModel))
}

func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.ListenAddr) == "" {
		errs = append(errs, errors.New("listen address must not be empty"))
	}
	if strings.TrimSpace(c.DataDir) == "" {
		errs = append(errs, errors.New("data directory must not be empty"))
	}
	if strings.TrimSpace(c.InboxDir) == "" {
		errs = append(errs, errors.New("inbox directory must not be empty"))
	}
	if c.InboxPollInterval <= 0 {
		errs = append(errs, errors.New("inbox poll interval must be positive"))
	}
	if strings.TrimSpace(c.AuthToken) == "" {
		errs = append(errs, errors.New("HEARD_AUTH_TOKEN (or --auth-token or server.auth_token in config.yaml) is required"))
	}
	if c.MaxUploadBytes <= 0 {
		errs = append(errs, errors.New("max upload bytes must be positive"))
	}

	asrProvider := strings.ToLower(strings.TrimSpace(c.ASRProvider))
	switch asrProvider {
	case "", "disabled":
	case "openai_compat", "deepgram":
		if err := validateHTTPURL("HEARD_ASR_BASE_URL", c.ASRBaseURL); err != nil {
			errs = append(errs, err)
		}
		if strings.TrimSpace(c.ASRAPIKey) == "" {
			errs = append(errs, errors.New("HEARD_ASR_API_KEY is required when HEARD_ASR_PROVIDER is enabled"))
		}
		if strings.TrimSpace(c.ASRModel) == "" {
			errs = append(errs, errors.New("HEARD_ASR_MODEL is required when HEARD_ASR_PROVIDER is enabled"))
		}
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_ASR_PROVIDER %q (expected disabled, openai_compat, or deepgram)", c.ASRProvider))
	}

	if c.EmbeddingEnabled() {
		if err := validateHTTPURL("HEARD_EMBEDDING_BASE_URL", c.EmbeddingBaseURL); err != nil {
			errs = append(errs, err)
		}
		if strings.TrimSpace(c.EmbeddingAPIKey) == "" {
			errs = append(errs, errors.New("HEARD_EMBEDDING_API_KEY is required when embedding provider is configured"))
		}
		if strings.TrimSpace(c.EmbeddingModel) == "" {
			errs = append(errs, errors.New("HEARD_EMBEDDING_MODEL is required when embedding provider is configured"))
		}
	}

	if c.LLMEnabled() {
		if err := validateHTTPURL("HEARD_LLM_BASE_URL", c.LLMBaseURL); err != nil {
			errs = append(errs, err)
		}
		if strings.TrimSpace(c.LLMAPIKey) == "" {
			errs = append(errs, errors.New("HEARD_LLM_API_KEY is required when LLM provider is configured"))
		}
		if strings.TrimSpace(c.LLMModel) == "" {
			errs = append(errs, errors.New("HEARD_LLM_MODEL is required when LLM provider is configured"))
		}
	}

	if c.CorrectionEnabled {
		if err := validateHTTPURL("HEARD_LLM_CORRECT_BASE_URL", c.EffectiveCorrectionBaseURL()); err != nil {
			errs = append(errs, err)
		}
		if c.EffectiveCorrectionAPIKey() == "" {
			errs = append(errs, errors.New("HEARD_LLM_CORRECT_API_KEY (or HEARD_LLM_API_KEY) is required when HEARD_CORRECTION_ENABLED is true"))
		}
		if c.EffectiveCorrectionModel() == "" {
			errs = append(errs, errors.New("HEARD_LLM_CORRECT_MODEL (or HEARD_LLM_MODEL) is required when HEARD_CORRECTION_ENABLED is true"))
		}
	}

	if c.CorrectionMaxWindowTokens <= 0 {
		errs = append(errs, errors.New("HEARD_CORRECTION_MAX_WINDOW_TOKENS must be positive"))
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

	vadMode := strings.ToLower(strings.TrimSpace(c.VADMode))
	switch vadMode {
	case "auto", "ffmpeg", "disabled":
	case "silero":
		if strings.TrimSpace(c.VADSileroBin) == "" {
			errs = append(errs, errors.New("HEARD_VAD_SILERO_BIN is required when HEARD_VAD_MODE is silero"))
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
	if c.VADTrimSilenceGap < 0 {
		errs = append(errs, errors.New("HEARD_VAD_TRIM_SILENCE_GAP must be >= 0"))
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

	if c.PlaudPollInterval <= 0 {
		errs = append(errs, errors.New("HEARD_PLAUD_POLL_INTERVAL must be positive"))
	}
	if c.PlaudMaxFileBytes <= 0 || c.PlaudMaxFileBytes > DefaultPlaudMaxFileBytes {
		errs = append(errs, fmt.Errorf("HEARD_PLAUD_MAX_FILE_BYTES must be between 1 and %d", DefaultPlaudMaxFileBytes))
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
	if c.AnkerLarkMaxFileBytes <= 0 || c.AnkerLarkMaxFileBytes > MaxAnkerLarkFileBytes {
		errs = append(errs, fmt.Errorf("HEARD_ANKER_LARK_MAX_FILE_BYTES must be between 1 and %d bytes", MaxAnkerLarkFileBytes))
	}

	vpMode := strings.ToLower(strings.TrimSpace(c.VoiceprintMode))
	switch vpMode {
	case "", "disabled", "cli", "http":
	default:
		errs = append(errs, fmt.Errorf("unsupported HEARD_VOICEPRINT_MODE %q (expected disabled, cli, or http)", c.VoiceprintMode))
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
	if c.VoiceprintEnabled {
		if strings.TrimSpace(c.VoiceprintModelID) == "" {
			errs = append(errs, errors.New("HEARD_VOICEPRINT_MODEL_ID is required when HEARD_VOICEPRINT_ENABLED is true"))
		}
		switch vpMode {
		case "cli":
			if strings.TrimSpace(c.VoiceprintBin) == "" {
				errs = append(errs, errors.New("HEARD_VOICEPRINT_BIN is required when voiceprint mode is cli"))
			}
			if strings.TrimSpace(c.VoiceprintModelPath) == "" {
				errs = append(errs, errors.New("HEARD_VOICEPRINT_MODEL_PATH is required when voiceprint mode is cli"))
			}
		case "http":
			if err := validateHTTPURL("HEARD_VOICEPRINT_ENDPOINT", c.VoiceprintEndpoint); err != nil {
				errs = append(errs, err)
			}
		default:
			errs = append(errs, errors.New("HEARD_VOICEPRINT_MODE must be cli or http when HEARD_VOICEPRINT_ENABLED is true"))
		}
	}

	return errors.Join(errs...)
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
		ListenAddr:                DefaultListenAddr,
		DataDir:                   DefaultDataDir,
		InboxPollInterval:         DefaultInboxPollInterval,
		MaxUploadBytes:            DefaultMaxUploadBytes,
		ASRLanguage:               DefaultASRLanguage,
		CorrectionMaxWindowTokens: DefaultCorrectionMaxWindowTokens,
		PipelineWorkers:           DefaultPipelineWorkers,
		PipelineLeaseTTL:          DefaultPipelineLeaseTTL,
		PipelinePollInterval:      DefaultPipelinePollInterval,
		FFmpegBin:                 DefaultFFmpegBin,
		ShortEpisodeMaxDuration:   DefaultShortEpisodeMaxDuration,
		VADMode:                   DefaultVADMode,
		VADMinDuration:            DefaultVADMinDuration,
		VADSileroThreshold:        DefaultVADSileroThreshold,
		VADMinGap:                 DefaultVADMinGap,
		VADMaxEpisodeDuration:     DefaultVADMaxEpisodeDuration,
		VADTrimSilenceGap:         DefaultVADTrimSilenceGap,
		VADMinSpeechDuration:      DefaultVADMinSpeechDuration,
		VADPadding:                DefaultVADPadding,
		VADFFmpegNoiseDB:          DefaultVADFFmpegNoiseDB,
		PlaudAPIBaseURL:           DefaultPlaudAPIBaseURL,
		PlaudPollInterval:         DefaultPlaudPollInterval,
		PlaudMaxFileBytes:         DefaultPlaudMaxFileBytes,
		AnkerLarkBin:              DefaultAnkerLarkBin,
		AnkerLarkOwnerIDs:         DefaultAnkerLarkOwnerIDs,
		AnkerLarkFilterMode:       DefaultAnkerLarkFilterMode,
		AnkerLarkPollInterval:          DefaultAnkerLarkPollInterval,
		AnkerLarkCommandTimeout:        DefaultAnkerLarkCommandTimeout,
		AnkerLarkMaxFileBytes:          DefaultAnkerLarkMaxFileBytes,
		VoiceprintMode:                 DefaultVoiceprintMode,
		VoiceprintHighThreshold:        DefaultVoiceprintHighThreshold,
		VoiceprintLowThreshold:         DefaultVoiceprintLowThreshold,
		VoiceprintMargin:               DefaultVoiceprintMargin,
		VoiceprintAutoBindSelf:         DefaultVoiceprintAutoBindSelf,
		VoiceprintMaxSamplesPerSpeaker: DefaultVoiceprintMaxSamplesPerSpk,
		VoiceprintTimeout:              DefaultVoiceprintTimeout,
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

func LoadLookup(args []string, lookupEnv func(string) (string, bool)) (Config, error) {
	var (
		flagCfg        = defaultConfig()
		flagConfigPath string
	)
	fs := flag.NewFlagSet("heard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bindFlags(fs, &flagCfg, &flagConfigPath)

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
	}

	// Bootstrap config file path: explicit --config / HEARD_CONFIG (required), or probe <data-dir>/config.yaml (optional).
	var (
		configPath         string
		explicitConfigPath bool
	)
	if visited["config"] {
		configPath = strings.TrimSpace(flagConfigPath)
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
	applyVisitedFlags(&cfg, flagCfg, visited)

	normalizeConfig(&cfg)

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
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

	applyEnvString("HEARD_LISTEN_ADDR", &cfg.ListenAddr)
	applyEnvString("HEARD_DATA_DIR", &cfg.DataDir)
	applyEnvString("HEARD_INBOX_DIR", &cfg.InboxDir)
	if err := applyEnvDuration("HEARD_INBOX_POLL_INTERVAL", &cfg.InboxPollInterval); err != nil {
		return err
	}
	applyEnvString("HEARD_AUTH_TOKEN", &cfg.AuthToken)
	if err := applyEnvInt64("HEARD_MAX_UPLOAD_BYTES", &cfg.MaxUploadBytes); err != nil {
		return err
	}

	applyEnvString("HEARD_ASR_PROVIDER", &cfg.ASRProvider)
	applyEnvString("HEARD_ASR_BASE_URL", &cfg.ASRBaseURL)
	applyEnvString("HEARD_ASR_API_KEY", &cfg.ASRAPIKey)
	applyEnvString("HEARD_ASR_MODEL", &cfg.ASRModel)
	applyEnvString("HEARD_ASR_LANGUAGE", &cfg.ASRLanguage)
	applyEnvString("HEARD_EMBEDDING_BASE_URL", &cfg.EmbeddingBaseURL)
	applyEnvString("HEARD_EMBEDDING_API_KEY", &cfg.EmbeddingAPIKey)
	applyEnvString("HEARD_EMBEDDING_MODEL", &cfg.EmbeddingModel)
	applyEnvString("HEARD_LLM_BASE_URL", &cfg.LLMBaseURL)
	applyEnvString("HEARD_LLM_API_KEY", &cfg.LLMAPIKey)
	applyEnvString("HEARD_LLM_MODEL", &cfg.LLMModel)
	if err := applyEnvBool("HEARD_CORRECTION_ENABLED", &cfg.CorrectionEnabled); err != nil {
		return err
	}
	applyEnvString("HEARD_LLM_CORRECT_BASE_URL", &cfg.CorrectionBaseURL)
	applyEnvString("HEARD_LLM_CORRECT_API_KEY", &cfg.CorrectionAPIKey)
	applyEnvString("HEARD_LLM_CORRECT_MODEL", &cfg.CorrectionModel)
	if err := applyEnvInt("HEARD_CORRECTION_MAX_WINDOW_TOKENS", &cfg.CorrectionMaxWindowTokens); err != nil {
		return err
	}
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

	applyEnvString("HEARD_VAD_MODE", &cfg.VADMode)
	if err := applyEnvDuration("HEARD_VAD_MIN_DURATION", &cfg.VADMinDuration); err != nil {
		return err
	}
	applyEnvString("HEARD_VAD_SILERO_BIN", &cfg.VADSileroBin)
	applyEnvString("HEARD_VAD_SILERO_MODEL", &cfg.VADSileroModel)
	if err := applyEnvFloat64("HEARD_VAD_SILERO_THRESHOLD", &cfg.VADSileroThreshold); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_MIN_GAP", &cfg.VADMinGap); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_MAX_EPISODE_DURATION", &cfg.VADMaxEpisodeDuration); err != nil {
		return err
	}
	if err := applyEnvDuration("HEARD_VAD_TRIM_SILENCE_GAP", &cfg.VADTrimSilenceGap); err != nil {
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
	if err := applyEnvInt64("HEARD_PLAUD_MAX_FILE_BYTES", &cfg.PlaudMaxFileBytes); err != nil {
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
	if err := applyEnvInt64("HEARD_ANKER_LARK_MAX_FILE_BYTES", &cfg.AnkerLarkMaxFileBytes); err != nil {
		return err
	}

	if err := applyEnvBool("HEARD_VOICEPRINT_ENABLED", &cfg.VoiceprintEnabled); err != nil {
		return err
	}
	applyEnvString("HEARD_VOICEPRINT_MODE", &cfg.VoiceprintMode)
	applyEnvString("HEARD_VOICEPRINT_BIN", &cfg.VoiceprintBin)
	applyEnvString("HEARD_VOICEPRINT_ENDPOINT", &cfg.VoiceprintEndpoint)
	applyEnvString("HEARD_VOICEPRINT_MODEL_ID", &cfg.VoiceprintModelID)
	applyEnvString("HEARD_VOICEPRINT_MODEL_PATH", &cfg.VoiceprintModelPath)
	applyEnvString("HEARD_VOICEPRINT_VAD_MODEL_PATH", &cfg.VoiceprintVADModelPath)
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

	return nil
}

func applyVisitedFlags(cfg *Config, flagCfg Config, visited map[string]bool) {
	for name := range visited {
		switch name {
		case "config":
		case "listen":
			cfg.ListenAddr = flagCfg.ListenAddr
		case "data-dir":
			cfg.DataDir = flagCfg.DataDir
		case "inbox-dir":
			cfg.InboxDir = flagCfg.InboxDir
		case "inbox-poll-interval":
			cfg.InboxPollInterval = flagCfg.InboxPollInterval
		case "auth-token":
			cfg.AuthToken = flagCfg.AuthToken
		case "max-upload-bytes":
			cfg.MaxUploadBytes = flagCfg.MaxUploadBytes
		case "asr-provider":
			cfg.ASRProvider = flagCfg.ASRProvider
		case "asr-base-url":
			cfg.ASRBaseURL = flagCfg.ASRBaseURL
		case "asr-api-key":
			cfg.ASRAPIKey = flagCfg.ASRAPIKey
		case "asr-model":
			cfg.ASRModel = flagCfg.ASRModel
		case "asr-language":
			cfg.ASRLanguage = flagCfg.ASRLanguage
		case "embedding-base-url":
			cfg.EmbeddingBaseURL = flagCfg.EmbeddingBaseURL
		case "embedding-api-key":
			cfg.EmbeddingAPIKey = flagCfg.EmbeddingAPIKey
		case "embedding-model":
			cfg.EmbeddingModel = flagCfg.EmbeddingModel
		case "llm-base-url":
			cfg.LLMBaseURL = flagCfg.LLMBaseURL
		case "llm-api-key":
			cfg.LLMAPIKey = flagCfg.LLMAPIKey
		case "llm-model":
			cfg.LLMModel = flagCfg.LLMModel
		case "correction-enabled":
			cfg.CorrectionEnabled = flagCfg.CorrectionEnabled
		case "llm-correct-base-url":
			cfg.CorrectionBaseURL = flagCfg.CorrectionBaseURL
		case "llm-correct-api-key":
			cfg.CorrectionAPIKey = flagCfg.CorrectionAPIKey
		case "llm-correct-model":
			cfg.CorrectionModel = flagCfg.CorrectionModel
		case "correction-max-window-tokens":
			cfg.CorrectionMaxWindowTokens = flagCfg.CorrectionMaxWindowTokens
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
		case "vad-mode":
			cfg.VADMode = flagCfg.VADMode
		case "vad-min-duration":
			cfg.VADMinDuration = flagCfg.VADMinDuration
		case "vad-silero-bin":
			cfg.VADSileroBin = flagCfg.VADSileroBin
		case "vad-silero-model":
			cfg.VADSileroModel = flagCfg.VADSileroModel
		case "vad-silero-threshold":
			cfg.VADSileroThreshold = flagCfg.VADSileroThreshold
		case "vad-min-gap":
			cfg.VADMinGap = flagCfg.VADMinGap
		case "vad-max-episode-duration":
			cfg.VADMaxEpisodeDuration = flagCfg.VADMaxEpisodeDuration
		case "vad-trim-silence-gap":
			cfg.VADTrimSilenceGap = flagCfg.VADTrimSilenceGap
		case "vad-min-speech-duration":
			cfg.VADMinSpeechDuration = flagCfg.VADMinSpeechDuration
		case "vad-padding":
			cfg.VADPadding = flagCfg.VADPadding
		case "vad-ffmpeg-noise-db":
			cfg.VADFFmpegNoiseDB = flagCfg.VADFFmpegNoiseDB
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
		case "plaud-max-file-bytes":
			cfg.PlaudMaxFileBytes = flagCfg.PlaudMaxFileBytes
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
		case "anker-lark-max-file-bytes":
			cfg.AnkerLarkMaxFileBytes = flagCfg.AnkerLarkMaxFileBytes
		case "voiceprint-enabled":
			cfg.VoiceprintEnabled = flagCfg.VoiceprintEnabled
		case "voiceprint-mode":
			cfg.VoiceprintMode = flagCfg.VoiceprintMode
		case "voiceprint-bin":
			cfg.VoiceprintBin = flagCfg.VoiceprintBin
		case "voiceprint-endpoint":
			cfg.VoiceprintEndpoint = flagCfg.VoiceprintEndpoint
		case "voiceprint-model-id":
			cfg.VoiceprintModelID = flagCfg.VoiceprintModelID
		case "voiceprint-model-path":
			cfg.VoiceprintModelPath = flagCfg.VoiceprintModelPath
		case "voiceprint-vad-model-path":
			cfg.VoiceprintVADModelPath = flagCfg.VoiceprintVADModelPath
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
		}
	}
}

func normalizeConfig(cfg *Config) {
	cfg.ListenAddr = strings.TrimSpace(cfg.ListenAddr)
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.InboxDir = strings.TrimSpace(cfg.InboxDir)
	cfg.AuthToken = strings.TrimSpace(cfg.AuthToken)
	cfg.ASRProvider = strings.ToLower(strings.TrimSpace(cfg.ASRProvider))
	cfg.ASRBaseURL = strings.TrimSpace(cfg.ASRBaseURL)
	cfg.ASRAPIKey = strings.TrimSpace(cfg.ASRAPIKey)
	cfg.ASRModel = strings.TrimSpace(cfg.ASRModel)
	cfg.ASRLanguage = strings.TrimSpace(cfg.ASRLanguage)
	cfg.EmbeddingBaseURL = strings.TrimSpace(cfg.EmbeddingBaseURL)
	cfg.EmbeddingAPIKey = strings.TrimSpace(cfg.EmbeddingAPIKey)
	cfg.EmbeddingModel = strings.TrimSpace(cfg.EmbeddingModel)
	cfg.LLMBaseURL = strings.TrimSpace(cfg.LLMBaseURL)
	cfg.LLMAPIKey = strings.TrimSpace(cfg.LLMAPIKey)
	cfg.LLMModel = strings.TrimSpace(cfg.LLMModel)
	cfg.CorrectionBaseURL = strings.TrimSpace(cfg.CorrectionBaseURL)
	cfg.CorrectionAPIKey = strings.TrimSpace(cfg.CorrectionAPIKey)
	cfg.CorrectionModel = strings.TrimSpace(cfg.CorrectionModel)
	cfg.FFmpegBin = strings.TrimSpace(cfg.FFmpegBin)
	cfg.VADMode = strings.ToLower(strings.TrimSpace(cfg.VADMode))
	cfg.VADSileroBin = strings.TrimSpace(cfg.VADSileroBin)
	cfg.VADSileroModel = strings.TrimSpace(cfg.VADSileroModel)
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
	cfg.VoiceprintBin = strings.TrimSpace(cfg.VoiceprintBin)
	cfg.VoiceprintEndpoint = strings.TrimSpace(cfg.VoiceprintEndpoint)
	cfg.VoiceprintModelID = strings.TrimSpace(cfg.VoiceprintModelID)
	cfg.VoiceprintModelPath = strings.TrimSpace(cfg.VoiceprintModelPath)
	cfg.VoiceprintVADModelPath = strings.TrimSpace(cfg.VoiceprintVADModelPath)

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
	var configPath string
	fs := flag.NewFlagSet("heard", flag.ContinueOnError)
	fs.SetOutput(w)
	bindFlags(fs, &cfg, &configPath)
	fs.PrintDefaults()
}

func bindFlags(fs *flag.FlagSet, cfg *Config, configPath *string) {
	fs.StringVar(configPath, "config", "", "Path to YAML config file (default: <data-dir>/config.yaml if present)")
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory for SQLite DB and archives")
	fs.StringVar(&cfg.InboxDir, "inbox-dir", cfg.InboxDir, "Inbox directory to watch for dropped audio files")
	fs.DurationVar(&cfg.InboxPollInterval, "inbox-poll-interval", cfg.InboxPollInterval, "Inbox polling interval")
	fs.StringVar(&cfg.AuthToken, "auth-token", cfg.AuthToken, "Bearer token required for API requests")
	fs.Int64Var(&cfg.MaxUploadBytes, "max-upload-bytes", cfg.MaxUploadBytes, "Maximum allowed HTTP upload size in bytes")
	fs.StringVar(&cfg.ASRProvider, "asr-provider", cfg.ASRProvider, "Cloud ASR provider (disabled, openai_compat, deepgram)")
	fs.StringVar(&cfg.ASRBaseURL, "asr-base-url", cfg.ASRBaseURL, "Cloud ASR base URL")
	fs.StringVar(&cfg.ASRAPIKey, "asr-api-key", cfg.ASRAPIKey, "Cloud ASR API key")
	fs.StringVar(&cfg.ASRModel, "asr-model", cfg.ASRModel, "Cloud ASR model")
	fs.StringVar(&cfg.ASRLanguage, "asr-language", cfg.ASRLanguage, "Cloud ASR language code")
	fs.StringVar(&cfg.EmbeddingBaseURL, "embedding-base-url", cfg.EmbeddingBaseURL, "Cloud embedding base URL")
	fs.StringVar(&cfg.EmbeddingAPIKey, "embedding-api-key", cfg.EmbeddingAPIKey, "Cloud embedding API key")
	fs.StringVar(&cfg.EmbeddingModel, "embedding-model", cfg.EmbeddingModel, "Cloud embedding model")
	fs.StringVar(&cfg.LLMBaseURL, "llm-base-url", cfg.LLMBaseURL, "Cloud LLM base URL")
	fs.StringVar(&cfg.LLMAPIKey, "llm-api-key", cfg.LLMAPIKey, "Cloud LLM API key")
	fs.StringVar(&cfg.LLMModel, "llm-model", cfg.LLMModel, "Cloud LLM model")
	fs.BoolVar(&cfg.CorrectionEnabled, "correction-enabled", cfg.CorrectionEnabled, "Enable optional LLM sparse transcript typo correction")
	fs.StringVar(&cfg.CorrectionBaseURL, "llm-correct-base-url", cfg.CorrectionBaseURL, "Cloud LLM base URL for transcript correction")
	fs.StringVar(&cfg.CorrectionAPIKey, "llm-correct-api-key", cfg.CorrectionAPIKey, "Cloud LLM API key for transcript correction")
	fs.StringVar(&cfg.CorrectionModel, "llm-correct-model", cfg.CorrectionModel, "Cloud LLM model for transcript correction")
	fs.IntVar(&cfg.CorrectionMaxWindowTokens, "correction-max-window-tokens", cfg.CorrectionMaxWindowTokens, "Maximum estimated prompt tokens per LLM transcript correction window")
	fs.IntVar(&cfg.PipelineWorkers, "pipeline-workers", cfg.PipelineWorkers, "Number of concurrent pipeline workers")
	fs.DurationVar(&cfg.PipelineLeaseTTL, "pipeline-lease-ttl", cfg.PipelineLeaseTTL, "Lease TTL for claimed pipeline jobs")
	fs.DurationVar(&cfg.PipelinePollInterval, "pipeline-poll-interval", cfg.PipelinePollInterval, "Pipeline job polling interval")
	fs.StringVar(&cfg.FFmpegBin, "ffmpeg-bin", cfg.FFmpegBin, "Path to ffmpeg binary")
	fs.DurationVar(&cfg.ShortEpisodeMaxDuration, "short-episode-max-duration", cfg.ShortEpisodeMaxDuration, "Maximum duration for lightweight short-episode summary without LLM (0 disables)")
	fs.StringVar(&cfg.VADMode, "vad-mode", cfg.VADMode, "Continuous audio VAD backend (auto, silero, ffmpeg, disabled)")
	fs.DurationVar(&cfg.VADMinDuration, "vad-min-duration", cfg.VADMinDuration, "Minimum mono recording duration to route through VAD slicing")
	fs.StringVar(&cfg.VADSileroBin, "vad-silero-bin", cfg.VADSileroBin, "Path to Silero VAD CLI binary")
	fs.StringVar(&cfg.VADSileroModel, "vad-silero-model", cfg.VADSileroModel, "Optional path to Silero VAD ONNX model file")
	fs.Float64Var(&cfg.VADSileroThreshold, "vad-silero-threshold", cfg.VADSileroThreshold, "Silero VAD speech probability threshold (0..1)")
	fs.DurationVar(&cfg.VADMinGap, "vad-min-gap", cfg.VADMinGap, "Minimum silence gap to split continuous audio into distinct episodes")
	fs.DurationVar(&cfg.VADMaxEpisodeDuration, "vad-max-episode-duration", cfg.VADMaxEpisodeDuration, "Maximum duration of a single sliced episode")
	fs.DurationVar(&cfg.VADTrimSilenceGap, "vad-trim-silence-gap", cfg.VADTrimSilenceGap, "Excise intra-episode silence gaps at least this long before ASR (0 disables)")
	fs.DurationVar(&cfg.VADMinSpeechDuration, "vad-min-speech-duration", cfg.VADMinSpeechDuration, "Minimum active speech duration required to keep an episode")
	fs.DurationVar(&cfg.VADPadding, "vad-padding", cfg.VADPadding, "Padding added around detected speech segments")
	fs.Float64Var(&cfg.VADFFmpegNoiseDB, "vad-ffmpeg-noise-db", cfg.VADFFmpegNoiseDB, "FFmpeg silencedetect noise floor in dB (-90..-5)")
	fs.BoolVar(&cfg.PlaudEnabled, "plaud-enabled", cfg.PlaudEnabled, "Enable Plaud V2 incremental pull sync")
	fs.StringVar(&cfg.PlaudAPIBaseURL, "plaud-api-base", cfg.PlaudAPIBaseURL, "Plaud Developer API base URL")
	fs.StringVar(&cfg.PlaudReadAPIBaseURL, "plaud-read-api-base", cfg.PlaudReadAPIBaseURL, "Optional Plaud V2 read API base URL override")
	fs.StringVar(&cfg.PlaudRefreshURL, "plaud-refresh-url", cfg.PlaudRefreshURL, "Optional Plaud OAuth token refresh URL override")
	fs.StringVar(&cfg.PlaudTokenFile, "plaud-token-file", cfg.PlaudTokenFile, "Path to Plaud OAuth token JSON file (0600)")
	fs.StringVar(&cfg.PlaudClientID, "plaud-client-id", cfg.PlaudClientID, "Optional Plaud OAuth2 client_id for headless token refresh")
	fs.DurationVar(&cfg.PlaudPollInterval, "plaud-poll-interval", cfg.PlaudPollInterval, "Plaud pull sync polling interval")
	fs.Int64Var(&cfg.PlaudMaxFileBytes, "plaud-max-file-bytes", cfg.PlaudMaxFileBytes, "Maximum Plaud audio file size in bytes (up to 512 MiB)")
	fs.BoolVar(&cfg.AnkerLarkEnabled, "anker-lark-enabled", cfg.AnkerLarkEnabled, "Enable Anker recording bean pull sync via lark-cli")
	fs.StringVar(&cfg.AnkerLarkBin, "anker-lark-bin", cfg.AnkerLarkBin, "Path to lark-cli binary")
	fs.StringVar(&cfg.AnkerLarkProfile, "anker-lark-profile", cfg.AnkerLarkProfile, "Optional lark-cli profile name")
	fs.StringVar(&cfg.AnkerLarkOwnerIDs, "anker-lark-owner-ids", cfg.AnkerLarkOwnerIDs, "Comma-separated Feishu owner IDs for minutes search")
	fs.StringVar(&cfg.AnkerLarkFilterMode, "anker-lark-filter-mode", cfg.AnkerLarkFilterMode, "Anker lark filter mode (anker, audio_only, all)")
	fs.DurationVar(&cfg.AnkerLarkPollInterval, "anker-lark-poll-interval", cfg.AnkerLarkPollInterval, "Anker lark pull sync polling interval")
	fs.DurationVar(&cfg.AnkerLarkCommandTimeout, "anker-lark-command-timeout", cfg.AnkerLarkCommandTimeout, "Per-command timeout for lark-cli and media HEAD requests")
	fs.Int64Var(&cfg.AnkerLarkMaxFileBytes, "anker-lark-max-file-bytes", cfg.AnkerLarkMaxFileBytes, "Maximum allowed media download size in bytes for Anker lark pull sync")
	fs.BoolVar(&cfg.VoiceprintEnabled, "voiceprint-enabled", cfg.VoiceprintEnabled, "Enable self-contained cross-session voiceprint recognition")
	fs.StringVar(&cfg.VoiceprintMode, "voiceprint-mode", cfg.VoiceprintMode, "Voiceprint extractor mode (disabled, cli, http)")
	fs.StringVar(&cfg.VoiceprintBin, "voiceprint-bin", cfg.VoiceprintBin, "Path to local ONNX voiceprint helper binary (cli mode)")
	fs.StringVar(&cfg.VoiceprintEndpoint, "voiceprint-endpoint", cfg.VoiceprintEndpoint, "Loopback/local HTTP endpoint for voiceprint helper sidecar (http mode)")
	fs.StringVar(&cfg.VoiceprintModelID, "voiceprint-model-id", cfg.VoiceprintModelID, "Stable identifier for the active voiceprint ONNX model")
	fs.StringVar(&cfg.VoiceprintModelPath, "voiceprint-model-path", cfg.VoiceprintModelPath, "Path to voiceprint ONNX model file (cli mode)")
	fs.StringVar(&cfg.VoiceprintVADModelPath, "voiceprint-vad-model-path", cfg.VoiceprintVADModelPath, "Optional path to Silero VAD ONNX model file for voiceprint helper")
	fs.Float64Var(&cfg.VoiceprintHighThreshold, "voiceprint-high-threshold", cfg.VoiceprintHighThreshold, "High confidence cosine similarity threshold for voiceprint matching")
	fs.Float64Var(&cfg.VoiceprintLowThreshold, "voiceprint-low-threshold", cfg.VoiceprintLowThreshold, "Low confidence cosine similarity threshold for voiceprint matching")
	fs.Float64Var(&cfg.VoiceprintMargin, "voiceprint-margin", cfg.VoiceprintMargin, "Minimum cosine margin between top-1 and top-2 voiceprint candidates")
	fs.BoolVar(&cfg.VoiceprintAutoBindSelf, "voiceprint-auto-bind-self", cfg.VoiceprintAutoBindSelf, "Automatically pre-bind high-confidence self matches on single-track recordings")
	fs.IntVar(&cfg.VoiceprintMaxSamplesPerSpeaker, "voiceprint-max-samples-per-speaker", cfg.VoiceprintMaxSamplesPerSpeaker, "Maximum verified voiceprint embeddings retained per speaker per model")
	fs.DurationVar(&cfg.VoiceprintTimeout, "voiceprint-timeout", cfg.VoiceprintTimeout, "Timeout for each voiceprint extraction batch")
}
