package config

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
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
	DefaultPlaudAPIBaseURL           = "https://platform.plaud.ai/developer/api"
	DefaultPlaudPollInterval         = 5 * time.Minute
	DefaultPlaudMaxFileBytes         = int64(512 << 20)
	DefaultAnkerLarkBin              = "lark-cli"
	DefaultAnkerLarkOwnerIDs         = "me"
	DefaultAnkerLarkFilterMode       = "anker"
	DefaultAnkerLarkPollInterval     = 5 * time.Minute
	DefaultAnkerLarkCommandTimeout   = 30 * time.Second
	DefaultAnkerLarkMaxFileBytes     = int64(512 << 20)
	MaxAnkerLarkFileBytes            = int64(512 << 20)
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
		errs = append(errs, errors.New("HEARD_AUTH_TOKEN (or --auth-token) is required"))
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

func Load(args []string, getenv func(string) string) (Config, error) {
	cfg := Config{
		ListenAddr:                cmp.Or(strings.TrimSpace(getenv("HEARD_LISTEN_ADDR")), DefaultListenAddr),
		DataDir:                   cmp.Or(strings.TrimSpace(getenv("HEARD_DATA_DIR")), DefaultDataDir),
		InboxPollInterval:         DefaultInboxPollInterval,
		AuthToken:                 strings.TrimSpace(getenv("HEARD_AUTH_TOKEN")),
		MaxUploadBytes:            DefaultMaxUploadBytes,
		ASRProvider:               strings.ToLower(strings.TrimSpace(getenv("HEARD_ASR_PROVIDER"))),
		ASRBaseURL:                strings.TrimSpace(getenv("HEARD_ASR_BASE_URL")),
		ASRAPIKey:                 strings.TrimSpace(getenv("HEARD_ASR_API_KEY")),
		ASRModel:                  strings.TrimSpace(getenv("HEARD_ASR_MODEL")),
		ASRLanguage:               cmp.Or(strings.TrimSpace(getenv("HEARD_ASR_LANGUAGE")), DefaultASRLanguage),
		EmbeddingBaseURL:          strings.TrimSpace(getenv("HEARD_EMBEDDING_BASE_URL")),
		EmbeddingAPIKey:           strings.TrimSpace(getenv("HEARD_EMBEDDING_API_KEY")),
		EmbeddingModel:            strings.TrimSpace(getenv("HEARD_EMBEDDING_MODEL")),
		LLMBaseURL:                strings.TrimSpace(getenv("HEARD_LLM_BASE_URL")),
		LLMAPIKey:                 strings.TrimSpace(getenv("HEARD_LLM_API_KEY")),
		LLMModel:                  strings.TrimSpace(getenv("HEARD_LLM_MODEL")),
		CorrectionBaseURL:         strings.TrimSpace(getenv("HEARD_LLM_CORRECT_BASE_URL")),
		CorrectionAPIKey:          strings.TrimSpace(getenv("HEARD_LLM_CORRECT_API_KEY")),
		CorrectionModel:           strings.TrimSpace(getenv("HEARD_LLM_CORRECT_MODEL")),
		CorrectionMaxWindowTokens: DefaultCorrectionMaxWindowTokens,
		PipelineWorkers:           DefaultPipelineWorkers,
		PipelineLeaseTTL:          DefaultPipelineLeaseTTL,
		PipelinePollInterval:      DefaultPipelinePollInterval,
		FFmpegBin:                 cmp.Or(strings.TrimSpace(getenv("HEARD_FFMPEG_BIN")), DefaultFFmpegBin),
		PlaudAPIBaseURL:           cmp.Or(strings.TrimSpace(getenv("HEARD_PLAUD_API_BASE")), DefaultPlaudAPIBaseURL),
		PlaudReadAPIBaseURL:       strings.TrimSpace(getenv("HEARD_PLAUD_READ_API_BASE")),
		PlaudRefreshURL:           strings.TrimSpace(getenv("HEARD_PLAUD_REFRESH_URL")),
		PlaudClientID:             strings.TrimSpace(getenv("HEARD_PLAUD_CLIENT_ID")),
		PlaudPollInterval:         DefaultPlaudPollInterval,
		PlaudMaxFileBytes:         DefaultPlaudMaxFileBytes,
		AnkerLarkBin:              cmp.Or(strings.TrimSpace(getenv("HEARD_ANKER_LARK_BIN")), DefaultAnkerLarkBin),
		AnkerLarkProfile:          strings.TrimSpace(getenv("HEARD_ANKER_LARK_PROFILE")),
		AnkerLarkOwnerIDs:         cmp.Or(strings.TrimSpace(getenv("HEARD_ANKER_LARK_OWNER_IDS")), DefaultAnkerLarkOwnerIDs),
		AnkerLarkFilterMode:       cmp.Or(strings.ToLower(strings.TrimSpace(getenv("HEARD_ANKER_LARK_FILTER_MODE"))), DefaultAnkerLarkFilterMode),
		AnkerLarkPollInterval:     DefaultAnkerLarkPollInterval,
		AnkerLarkCommandTimeout:   DefaultAnkerLarkCommandTimeout,
		AnkerLarkMaxFileBytes:     DefaultAnkerLarkMaxFileBytes,
	}

	if raw := strings.TrimSpace(getenv("HEARD_INBOX_POLL_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_INBOX_POLL_INTERVAL %q: %w", raw, err)
		}
		cfg.InboxPollInterval = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_MAX_UPLOAD_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_MAX_UPLOAD_BYTES %q: %w", raw, err)
		}
		cfg.MaxUploadBytes = n
	}

	if raw := strings.TrimSpace(getenv("HEARD_PIPELINE_WORKERS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_PIPELINE_WORKERS %q: %w", raw, err)
		}
		cfg.PipelineWorkers = n
	}

	if raw := strings.TrimSpace(getenv("HEARD_PIPELINE_LEASE_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_PIPELINE_LEASE_TTL %q: %w", raw, err)
		}
		cfg.PipelineLeaseTTL = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_CORRECTION_ENABLED")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_CORRECTION_ENABLED %q: %w", raw, err)
		}
		cfg.CorrectionEnabled = b
	}

	if raw := strings.TrimSpace(getenv("HEARD_CORRECTION_MAX_WINDOW_TOKENS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_CORRECTION_MAX_WINDOW_TOKENS %q: %w", raw, err)
		}
		cfg.CorrectionMaxWindowTokens = n
	}

	if raw := strings.TrimSpace(getenv("HEARD_PIPELINE_POLL_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_PIPELINE_POLL_INTERVAL %q: %w", raw, err)
		}
		cfg.PipelinePollInterval = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_PLAUD_ENABLED")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_PLAUD_ENABLED %q: %w", raw, err)
		}
		cfg.PlaudEnabled = b
	}

	if raw := strings.TrimSpace(getenv("HEARD_PLAUD_POLL_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_PLAUD_POLL_INTERVAL %q: %w", raw, err)
		}
		cfg.PlaudPollInterval = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_PLAUD_MAX_FILE_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_PLAUD_MAX_FILE_BYTES %q: %w", raw, err)
		}
		cfg.PlaudMaxFileBytes = n
	}

	if raw := strings.TrimSpace(getenv("HEARD_ANKER_LARK_ENABLED")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_ANKER_LARK_ENABLED %q: %w", raw, err)
		}
		cfg.AnkerLarkEnabled = b
	}

	if raw := strings.TrimSpace(getenv("HEARD_ANKER_LARK_POLL_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_ANKER_LARK_POLL_INTERVAL %q: %w", raw, err)
		}
		cfg.AnkerLarkPollInterval = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_ANKER_LARK_COMMAND_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_ANKER_LARK_COMMAND_TIMEOUT %q: %w", raw, err)
		}
		cfg.AnkerLarkCommandTimeout = d
	}

	if raw := strings.TrimSpace(getenv("HEARD_ANKER_LARK_MAX_FILE_BYTES")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("invalid HEARD_ANKER_LARK_MAX_FILE_BYTES %q: %w", raw, err)
		}
		cfg.AnkerLarkMaxFileBytes = n
	}

	envInboxDir := strings.TrimSpace(getenv("HEARD_INBOX_DIR"))
	envPlaudTokenFile := strings.TrimSpace(getenv("HEARD_PLAUD_TOKEN_FILE"))

	fs := flag.NewFlagSet("heard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bindFlags(fs, &cfg, envInboxDir, envPlaudTokenFile)

	if err := fs.Parse(args); err != nil {
		return Config{}, fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return Config{}, fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	cfg.ASRProvider = strings.ToLower(strings.TrimSpace(cfg.ASRProvider))
	cfg.AnkerLarkBin = strings.TrimSpace(cfg.AnkerLarkBin)
	cfg.AnkerLarkProfile = strings.TrimSpace(cfg.AnkerLarkProfile)
	cfg.AnkerLarkOwnerIDs = strings.TrimSpace(cfg.AnkerLarkOwnerIDs)
	cfg.AnkerLarkFilterMode = strings.ToLower(strings.TrimSpace(cfg.AnkerLarkFilterMode))
	effCorrAPIKey := cfg.EffectiveCorrectionAPIKey()
	cfg.CorrectionBaseURL = cfg.EffectiveCorrectionBaseURL()
	cfg.CorrectionAPIKey = effCorrAPIKey
	cfg.CorrectionModel = cfg.EffectiveCorrectionModel()
	if strings.TrimSpace(cfg.InboxDir) == "" {
		cfg.InboxDir = filepath.Join(cfg.DataDir, "inbox")
	}
	if strings.TrimSpace(cfg.PlaudTokenFile) == "" {
		cfg.PlaudTokenFile = cfg.DefaultPlaudTokenFile()
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func WriteFlagDefaults(w io.Writer) {
	cfg := Config{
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
		PlaudAPIBaseURL:           DefaultPlaudAPIBaseURL,
		PlaudPollInterval:         DefaultPlaudPollInterval,
		PlaudMaxFileBytes:         DefaultPlaudMaxFileBytes,
		AnkerLarkBin:              DefaultAnkerLarkBin,
		AnkerLarkOwnerIDs:         DefaultAnkerLarkOwnerIDs,
		AnkerLarkFilterMode:       DefaultAnkerLarkFilterMode,
		AnkerLarkPollInterval:     DefaultAnkerLarkPollInterval,
		AnkerLarkCommandTimeout:   DefaultAnkerLarkCommandTimeout,
		AnkerLarkMaxFileBytes:     DefaultAnkerLarkMaxFileBytes,
	}
	fs := flag.NewFlagSet("heard", flag.ContinueOnError)
	fs.SetOutput(w)
	bindFlags(fs, &cfg, "", "")
	fs.PrintDefaults()
}

func bindFlags(fs *flag.FlagSet, cfg *Config, defaultInboxDir, defaultPlaudTokenFile string) {
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory for SQLite DB and archives")
	fs.StringVar(&cfg.InboxDir, "inbox-dir", defaultInboxDir, "Inbox directory to watch for dropped audio files")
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
	fs.BoolVar(&cfg.PlaudEnabled, "plaud-enabled", cfg.PlaudEnabled, "Enable Plaud V2 incremental pull sync")
	fs.StringVar(&cfg.PlaudAPIBaseURL, "plaud-api-base", cfg.PlaudAPIBaseURL, "Plaud Developer API base URL")
	fs.StringVar(&cfg.PlaudReadAPIBaseURL, "plaud-read-api-base", cfg.PlaudReadAPIBaseURL, "Optional Plaud V2 read API base URL override")
	fs.StringVar(&cfg.PlaudRefreshURL, "plaud-refresh-url", cfg.PlaudRefreshURL, "Optional Plaud OAuth token refresh URL override")
	fs.StringVar(&cfg.PlaudTokenFile, "plaud-token-file", defaultPlaudTokenFile, "Path to Plaud OAuth token JSON file (0600)")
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
}
