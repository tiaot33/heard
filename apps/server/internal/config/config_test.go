package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadRequiresAuthToken(t *testing.T) {
	_, err := Load(nil, func(string) string { return "" })
	if err == nil {
		t.Fatal("expected error when HEARD_AUTH_TOKEN is missing")
	}
	if !strings.Contains(err.Error(), "HEARD_AUTH_TOKEN") {
		t.Fatalf("unexpected error: %v", err)
	}

	_, err = Load([]string{"--auth-token", "   "}, func(string) string { return "" })
	if err == nil {
		t.Fatal("expected error when auth token is whitespace")
	}
}

func TestLoadEnvAndFlagPrecedence(t *testing.T) {
	env := map[string]string{
		"HEARD_LISTEN_ADDR":         "0.0.0.0:9090",
		"HEARD_DATA_DIR":            "/var/lib/heard",
		"HEARD_INBOX_POLL_INTERVAL": "5s",
		"HEARD_AUTH_TOKEN":          "env-secret",
		"HEARD_MAX_UPLOAD_BYTES":    "1048576",
	}
	getenv := func(k string) string { return env[k] }

	cfg, err := Load(nil, getenv)
	if err != nil {
		t.Fatalf("Load from env failed: %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:9090" {
		t.Errorf("ListenAddr = %q, want 0.0.0.0:9090", cfg.ListenAddr)
	}
	if cfg.InboxDir != filepath.Join("/var/lib/heard", "inbox") {
		t.Errorf("InboxDir = %q, want %q", cfg.InboxDir, filepath.Join("/var/lib/heard", "inbox"))
	}
	if cfg.InboxPollInterval != 5*time.Second {
		t.Errorf("InboxPollInterval = %v, want 5s", cfg.InboxPollInterval)
	}
	if cfg.MaxUploadBytes != 1048576 {
		t.Errorf("MaxUploadBytes = %d, want 1048576", cfg.MaxUploadBytes)
	}

	cfg2, err := Load([]string{
		"--listen", "127.0.0.1:7777",
		"--inbox-dir", "/tmp/custom-inbox",
		"--auth-token", "flag-secret",
	}, getenv)
	if err != nil {
		t.Fatalf("Load with flags failed: %v", err)
	}
	if cfg2.ListenAddr != "127.0.0.1:7777" || cfg2.InboxDir != "/tmp/custom-inbox" || cfg2.AuthToken != "flag-secret" {
		t.Fatalf("flags did not override env: %+v", cfg2)
	}
}

func TestLoadRejectsInvalidEnv(t *testing.T) {
	_, err := Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_INBOX_POLL_INTERVAL":
			return "not-a-duration"
		default:
			return ""
		}
	})
	if err == nil {
		t.Fatal("expected error for invalid poll interval")
	}

	_, err = Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_MAX_UPLOAD_BYTES":
			return "-10"
		default:
			return ""
		}
	})
	if err == nil {
		t.Fatal("expected error for negative max upload bytes")
	}
}

func TestLoadPipelineDefaultsAndFailClosedValidation(t *testing.T) {
	baseEnv := func(overrides map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := overrides[k]; ok {
				return v
			}
			if k == "HEARD_AUTH_TOKEN" {
				return "secret"
			}
			return ""
		}
	}

	cfg, err := Load(nil, baseEnv(nil))
	if err != nil {
		t.Fatalf("Load default config failed: %v", err)
	}
	if cfg.PipelineEnabled() {
		t.Fatal("expected pipeline disabled by default")
	}
	if cfg.PipelineWorkers != DefaultPipelineWorkers || cfg.PipelineLeaseTTL != DefaultPipelineLeaseTTL || cfg.PipelinePollInterval != DefaultPipelinePollInterval || cfg.ASRLanguage != DefaultASRLanguage || cfg.FFmpegBin != DefaultFFmpegBin {
		t.Fatalf("unexpected pipeline defaults: %+v", cfg)
	}
	const thirtyMin48kStereoWAV = int64(30 * 60 * 48000 * 2 * 2)
	if cfg.MaxUploadBytes != DefaultMaxUploadBytes || DefaultMaxUploadBytes != 512<<20 || cfg.MaxUploadBytes <= thirtyMin48kStereoWAV {
		t.Fatalf("MaxUploadBytes = %d, want %d (> 30-min 48kHz stereo WAV %d)", cfg.MaxUploadBytes, int64(512<<20), thirtyMin48kStereoWAV)
	}

	cfgDisabled, err := Load(nil, baseEnv(map[string]string{"HEARD_ASR_PROVIDER": "disabled"}))
	if err != nil {
		t.Fatalf("Load disabled provider failed: %v", err)
	}
	if cfgDisabled.PipelineEnabled() {
		t.Fatal("expected pipeline disabled when HEARD_ASR_PROVIDER=disabled")
	}

	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{
			name: "missing all asr fields",
			env:  map[string]string{"HEARD_ASR_PROVIDER": "openai_compat"},
		},
		{
			name: "missing asr api key",
			env: map[string]string{
				"HEARD_ASR_PROVIDER": "openai_compat",
				"HEARD_ASR_BASE_URL": "https://api.example.com/v1",
				"HEARD_ASR_MODEL":    "whisper-1",
			},
		},
		{
			name: "missing asr model",
			env: map[string]string{
				"HEARD_ASR_PROVIDER": "deepgram",
				"HEARD_ASR_BASE_URL": "https://api.deepgram.com",
				"HEARD_ASR_API_KEY":  "dg-key",
			},
		},
		{
			name: "invalid asr url",
			env: map[string]string{
				"HEARD_ASR_PROVIDER": "openai_compat",
				"HEARD_ASR_BASE_URL": "not-a-url",
				"HEARD_ASR_API_KEY":  "k",
				"HEARD_ASR_MODEL":    "m",
			},
		},
		{
			name: "unsupported provider",
			env:  map[string]string{"HEARD_ASR_PROVIDER": "local_pytorch"},
		},
		{
			name: "partial embedding config",
			env: map[string]string{
				"HEARD_EMBEDDING_BASE_URL": "https://api.example.com/v1",
			},
		},
		{
			name: "partial llm config",
			env: map[string]string{
				"HEARD_LLM_MODEL": "gpt-4o-mini",
			},
		},
		{
			name: "invalid workers",
			env:  map[string]string{"HEARD_PIPELINE_WORKERS": "0"},
		},
		{
			name: "sub-millisecond lease ttl",
			env: map[string]string{
				"HEARD_ASR_PROVIDER":       "openai_compat",
				"HEARD_ASR_BASE_URL":       "https://api.example.com/v1",
				"HEARD_ASR_API_KEY":        "k",
				"HEARD_ASR_MODEL":          "m",
				"HEARD_PIPELINE_LEASE_TTL": "500us",
			},
		},
		{
			name: "asr url with fragment",
			env: map[string]string{
				"HEARD_ASR_PROVIDER": "openai_compat",
				"HEARD_ASR_BASE_URL": "https://api.example.com/v1#frag",
				"HEARD_ASR_API_KEY":  "k",
				"HEARD_ASR_MODEL":    "m",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(nil, baseEnv(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}

	fullCfg, err := Load(nil, baseEnv(map[string]string{
		"HEARD_ASR_PROVIDER":           "OPENAI_COMPAT",
		"HEARD_ASR_BASE_URL":           "https://asr.example.com/v1",
		"HEARD_ASR_API_KEY":            "asr-key",
		"HEARD_ASR_MODEL":              "whisper-1",
		"HEARD_ASR_LANGUAGE":           "zh",
		"HEARD_EMBEDDING_BASE_URL":     "https://emb.example.com/v1",
		"HEARD_EMBEDDING_API_KEY":      "emb-key",
		"HEARD_EMBEDDING_MODEL":        "text-embedding-3-small",
		"HEARD_LLM_BASE_URL":           "https://llm.example.com/v1",
		"HEARD_LLM_API_KEY":            "llm-key",
		"HEARD_LLM_MODEL":              "gpt-4o-mini",
		"HEARD_PIPELINE_WORKERS":       "2",
		"HEARD_PIPELINE_LEASE_TTL":     "3m",
		"HEARD_PIPELINE_POLL_INTERVAL": "1s",
		"HEARD_FFMPEG_BIN":             "/usr/bin/ffmpeg",
	}))
	if err != nil {
		t.Fatalf("Load full pipeline config failed: %v", err)
	}
	if !fullCfg.PipelineEnabled() || !fullCfg.EmbeddingEnabled() || !fullCfg.LLMEnabled() {
		t.Fatalf("expected all pipeline flags enabled: %+v", fullCfg)
	}
	if fullCfg.ASRProvider != "openai_compat" || fullCfg.PipelineWorkers != 2 || fullCfg.PipelineLeaseTTL != 3*time.Minute || fullCfg.FFmpegBin != "/usr/bin/ffmpeg" {
		t.Fatalf("unexpected loaded pipeline config: %+v", fullCfg)
	}
}

func TestLoadCorrectionConfigInheritanceAndValidation(t *testing.T) {
	baseEnv := func(overrides map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := overrides[k]; ok {
				return v
			}
			if k == "HEARD_AUTH_TOKEN" {
				return "secret"
			}
			return ""
		}
	}

	defCfg, err := Load(nil, baseEnv(nil))
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if defCfg.CorrectionEnabled {
		t.Fatal("expected CorrectionEnabled default false")
	}
	if defCfg.CorrectionMaxWindowTokens != DefaultCorrectionMaxWindowTokens {
		t.Fatalf("CorrectionMaxWindowTokens = %d, want %d", defCfg.CorrectionMaxWindowTokens, DefaultCorrectionMaxWindowTokens)
	}

	inherited, err := Load(nil, baseEnv(map[string]string{
		"HEARD_CORRECTION_ENABLED": "true",
		"HEARD_LLM_BASE_URL":       "https://llm.example.com/v1",
		"HEARD_LLM_API_KEY":        "llm-key",
		"HEARD_LLM_MODEL":          "gpt-4o-mini",
	}))
	if err != nil {
		t.Fatalf("Load inherited correction config: %v", err)
	}
	if !inherited.CorrectionEnabled ||
		inherited.CorrectionBaseURL != "https://llm.example.com/v1" ||
		inherited.CorrectionAPIKey != "llm-key" ||
		inherited.CorrectionModel != "gpt-4o-mini" {
		t.Fatalf("unexpected inherited correction config: %+v", inherited)
	}

	overridden, err := Load([]string{"--correction-enabled", "--correction-max-window-tokens", "64000"}, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":                 "https://llm.example.com/v1",
		"HEARD_LLM_API_KEY":                  "llm-key",
		"HEARD_LLM_MODEL":                    "gpt-4o",
		"HEARD_LLM_CORRECT_BASE_URL":         "https://fast.example.com/v1",
		"HEARD_LLM_CORRECT_API_KEY":          "fast-key",
		"HEARD_LLM_CORRECT_MODEL":            "gpt-4o-mini",
		"HEARD_CORRECTION_MAX_WINDOW_TOKENS": "16000",
	}))
	if err != nil {
		t.Fatalf("Load overridden correction config: %v", err)
	}
	if !overridden.CorrectionEnabled ||
		overridden.CorrectionBaseURL != "https://fast.example.com/v1" ||
		overridden.CorrectionAPIKey != "fast-key" ||
		overridden.CorrectionModel != "gpt-4o-mini" ||
		overridden.CorrectionMaxWindowTokens != 64000 {
		t.Fatalf("unexpected overridden correction config: %+v", overridden)
	}

	envWindow, err := Load(nil, baseEnv(map[string]string{
		"HEARD_CORRECTION_MAX_WINDOW_TOKENS": "48000",
	}))
	if err != nil {
		t.Fatalf("Load env window tokens: %v", err)
	}
	if envWindow.CorrectionMaxWindowTokens != 48000 {
		t.Fatalf("env CorrectionMaxWindowTokens = %d, want 48000", envWindow.CorrectionMaxWindowTokens)
	}

	standalone, err := Load(nil, baseEnv(map[string]string{
		"HEARD_CORRECTION_ENABLED":   "1",
		"HEARD_LLM_CORRECT_BASE_URL": "https://fast.example.com/v1",
		"HEARD_LLM_CORRECT_API_KEY":  "fast-key",
		"HEARD_LLM_CORRECT_MODEL":    "gpt-4o-mini",
	}))
	if err != nil {
		t.Fatalf("Load standalone correction config: %v", err)
	}
	if !standalone.CorrectionEnabled || standalone.LLMEnabled() {
		t.Fatalf("expected standalone correction without summary LLM: %+v", standalone)
	}

	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
	}{
		{
			name: "invalid bool env",
			env:  map[string]string{"HEARD_CORRECTION_ENABLED": "maybe"},
		},
		{
			name: "invalid window tokens env",
			env:  map[string]string{"HEARD_CORRECTION_MAX_WINDOW_TOKENS": "not-an-int"},
		},
		{
			name: "zero window tokens env",
			env:  map[string]string{"HEARD_CORRECTION_MAX_WINDOW_TOKENS": "0"},
		},
		{
			name: "negative window tokens flag",
			args: []string{"--correction-max-window-tokens", "-100"},
		},
		{
			name: "enabled without any llm config",
			env:  map[string]string{"HEARD_CORRECTION_ENABLED": "true"},
		},
		{
			name: "enabled missing api key",
			args: []string{"--correction-enabled"},
			env: map[string]string{
				"HEARD_LLM_CORRECT_BASE_URL": "https://fast.example.com/v1",
				"HEARD_LLM_CORRECT_MODEL":    "gpt-4o-mini",
			},
		},
		{
			name: "enabled missing model",
			env: map[string]string{
				"HEARD_CORRECTION_ENABLED":   "true",
				"HEARD_LLM_CORRECT_BASE_URL": "https://fast.example.com/v1",
				"HEARD_LLM_CORRECT_API_KEY":  "k",
			},
		},
		{
			name: "enabled invalid base url",
			env: map[string]string{
				"HEARD_CORRECTION_ENABLED":   "true",
				"HEARD_LLM_CORRECT_BASE_URL": "ftp://invalid",
				"HEARD_LLM_CORRECT_API_KEY":  "k",
				"HEARD_LLM_CORRECT_MODEL":    "m",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(tc.args, baseEnv(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoadCorrectionCrossOriginKeyIsolationAndURLValidation(t *testing.T) {
	baseEnv := func(overrides map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := overrides[k]; ok {
				return v
			}
			if k == "HEARD_AUTH_TOKEN" {
				return "secret"
			}
			return ""
		}
	}

	// Same origin with explicit default port should still inherit LLM API key.
	sameOrigin, err := Load(nil, baseEnv(map[string]string{
		"HEARD_CORRECTION_ENABLED":   "true",
		"HEARD_LLM_BASE_URL":         "https://llm.example.com/v1",
		"HEARD_LLM_API_KEY":          "summary-secret",
		"HEARD_LLM_MODEL":            "gpt-4o",
		"HEARD_LLM_CORRECT_BASE_URL": "https://LLM.EXAMPLE.COM:443/v2",
		"HEARD_LLM_CORRECT_MODEL":    "gpt-4o-mini",
	}))
	if err != nil {
		t.Fatalf("same-origin correction config should pass: %v", err)
	}
	if sameOrigin.CorrectionAPIKey != "summary-secret" {
		t.Fatalf("same-origin CorrectionAPIKey = %q, want summary-secret", sameOrigin.CorrectionAPIKey)
	}

	// Cross-origin URL overrides must NOT inherit HEARD_LLM_API_KEY.
	for _, tc := range []struct {
		name    string
		corrURL string
	}{
		{name: "different port", corrURL: "https://llm.example.com:8443/v1"},
		{name: "different host", corrURL: "https://other.example.com/v1"},
		{name: "https downgrade to http", corrURL: "http://llm.example.com/v1"},
	} {
		t.Run("cross_origin_"+tc.name, func(t *testing.T) {
			direct := Config{
				CorrectionEnabled: true,
				LLMBaseURL:        "https://llm.example.com/v1",
				LLMAPIKey:         "summary-secret",
				LLMModel:          "gpt-4o",
				CorrectionBaseURL: tc.corrURL,
			}
			if got := direct.EffectiveCorrectionAPIKey(); got != "" {
				t.Fatalf("EffectiveCorrectionAPIKey() = %q, want empty for %s", got, tc.name)
			}
			if _, err := Load(nil, baseEnv(map[string]string{
				"HEARD_CORRECTION_ENABLED":   "true",
				"HEARD_LLM_BASE_URL":         "https://llm.example.com/v1",
				"HEARD_LLM_API_KEY":          "summary-secret",
				"HEARD_LLM_MODEL":            "gpt-4o",
				"HEARD_LLM_CORRECT_BASE_URL": tc.corrURL,
			})); err == nil {
				t.Fatalf("expected error when cross-origin correction URL omits HEARD_LLM_CORRECT_API_KEY (%s)", tc.name)
			}
		})
	}

	// Invalid hostnames and out-of-range ports must fail startup validation.
	for _, badURL := range []string{
		"https://:443/v1",
		"https://example.test:99999/v1",
		"https://example.test:0/v1",
		"https://example.test:/v1",
	} {
		t.Run("bad_url_"+badURL, func(t *testing.T) {
			if _, err := Load(nil, baseEnv(map[string]string{
				"HEARD_CORRECTION_ENABLED":   "true",
				"HEARD_LLM_CORRECT_BASE_URL": badURL,
				"HEARD_LLM_CORRECT_API_KEY":  "corr-key",
				"HEARD_LLM_CORRECT_MODEL":    "gpt-4o-mini",
			})); err == nil {
				t.Fatalf("expected validation error for invalid URL %q", badURL)
			}
		})
	}
}

func TestLoadPlaudConfigDefaultsOverridesAndValidation(t *testing.T) {
	baseEnv := func(overrides map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := overrides[k]; ok {
				return v
			}
			if k == "HEARD_AUTH_TOKEN" {
				return "secret"
			}
			return ""
		}
	}

	defCfg, err := Load(nil, baseEnv(nil))
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if defCfg.PlaudEnabled ||
		defCfg.PlaudAPIBaseURL != DefaultPlaudAPIBaseURL ||
		defCfg.PlaudPollInterval != DefaultPlaudPollInterval ||
		defCfg.PlaudMaxFileBytes != DefaultPlaudMaxFileBytes ||
		defCfg.PlaudTokenFile != filepath.Join(DefaultDataDir, "plaud-tokens.json") {
		t.Fatalf("unexpected plaud defaults: %+v", defCfg)
	}

	cfg, err := Load([]string{"--plaud-enabled", "--plaud-poll-interval", "2m"}, baseEnv(map[string]string{
		"HEARD_DATA_DIR":             "/var/lib/heard",
		"HEARD_PLAUD_API_BASE":       "https://platform.plaud.cn/developer/api",
		"HEARD_PLAUD_READ_API_BASE":  "https://mcp.plaud.cn",
		"HEARD_PLAUD_REFRESH_URL":    "https://mcp.plaud.cn/token",
		"HEARD_PLAUD_CLIENT_ID":      "cid-1",
		"HEARD_PLAUD_MAX_FILE_BYTES": "1048576",
	}))
	if err != nil {
		t.Fatalf("Load enabled plaud config: %v", err)
	}
	if !cfg.PlaudEnabled ||
		cfg.PlaudAPIBaseURL != "https://platform.plaud.cn/developer/api" ||
		cfg.PlaudReadAPIBaseURL != "https://mcp.plaud.cn" ||
		cfg.PlaudRefreshURL != "https://mcp.plaud.cn/token" ||
		cfg.PlaudClientID != "cid-1" ||
		cfg.PlaudPollInterval != 2*time.Minute ||
		cfg.PlaudMaxFileBytes != 1048576 ||
		cfg.PlaudTokenFile != filepath.Join("/var/lib/heard", "plaud-tokens.json") {
		t.Fatalf("unexpected enabled plaud config: %+v", cfg)
	}

	for _, tc := range []struct {
		name      string
		env       map[string]string
		forbidStr string
	}{
		{name: "invalid bool", env: map[string]string{"HEARD_PLAUD_ENABLED": "nope"}},
		{name: "invalid poll interval", env: map[string]string{"HEARD_PLAUD_POLL_INTERVAL": "0s"}},
		{name: "exceeds 512 MiB cap", env: map[string]string{"HEARD_PLAUD_MAX_FILE_BYTES": "536870913"}},
		{name: "negative max file bytes", env: map[string]string{"HEARD_PLAUD_MAX_FILE_BYTES": "-1"}},
		{name: "invalid api base", env: map[string]string{"HEARD_PLAUD_ENABLED": "true", "HEARD_PLAUD_API_BASE": "ftp://plaud.ai"}},
		{name: "invalid read api base", env: map[string]string{"HEARD_PLAUD_ENABLED": "true", "HEARD_PLAUD_READ_API_BASE": "not-a-url"}},
		{name: "api base with query", env: map[string]string{"HEARD_PLAUD_ENABLED": "true", "HEARD_PLAUD_API_BASE": "https://platform.plaud.ai/developer/api?access_token=SECRET_Q"}, forbidStr: "SECRET_Q"},
		{name: "read base with userinfo", env: map[string]string{"HEARD_PLAUD_ENABLED": "true", "HEARD_PLAUD_READ_API_BASE": "https://user:SECRET_PASS@mcp.plaud.ai"}, forbidStr: "SECRET_PASS"},
		{name: "refresh url with query and fragment", env: map[string]string{"HEARD_PLAUD_ENABLED": "true", "HEARD_PLAUD_REFRESH_URL": "https://mcp.plaud.ai/token?access_token=EXAMPLE_SECRET#frag"}, forbidStr: "EXAMPLE_SECRET"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(nil, baseEnv(tc.env))
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
			if tc.forbidStr != "" && strings.Contains(err.Error(), tc.forbidStr) {
				t.Fatalf("validation error leaked secret %q: %v", tc.forbidStr, err)
			}
		})
	}
}

func TestLoadAnkerLarkConfigDefaultsPrecedenceAndValidation(t *testing.T) {
	baseEnv := func(overrides map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := overrides[k]; ok {
				return v
			}
			if k == "HEARD_AUTH_TOKEN" {
				return "secret"
			}
			return ""
		}
	}

	defCfg, err := Load(nil, baseEnv(nil))
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if defCfg.AnkerLarkEnabled ||
		defCfg.AnkerLarkBin != DefaultAnkerLarkBin ||
		defCfg.AnkerLarkProfile != "" ||
		defCfg.AnkerLarkOwnerIDs != DefaultAnkerLarkOwnerIDs ||
		defCfg.AnkerLarkFilterMode != DefaultAnkerLarkFilterMode ||
		defCfg.AnkerLarkPollInterval != DefaultAnkerLarkPollInterval ||
		defCfg.AnkerLarkCommandTimeout != DefaultAnkerLarkCommandTimeout ||
		defCfg.AnkerLarkMaxFileBytes != DefaultAnkerLarkMaxFileBytes {
		t.Fatalf("unexpected default AnkerLark config: %+v", defCfg)
	}

	envCfg, err := Load(nil, baseEnv(map[string]string{
		"HEARD_ANKER_LARK_ENABLED":         "true",
		"HEARD_ANKER_LARK_BIN":             "/opt/bin/lark-cli",
		"HEARD_ANKER_LARK_PROFILE":         "personal",
		"HEARD_ANKER_LARK_OWNER_IDS":       "ou_1,ou_2",
		"HEARD_ANKER_LARK_FILTER_MODE":     "AUDIO_ONLY",
		"HEARD_ANKER_LARK_POLL_INTERVAL":   "2m",
		"HEARD_ANKER_LARK_COMMAND_TIMEOUT": "45s",
		"HEARD_ANKER_LARK_MAX_FILE_BYTES":  "104857600",
	}))
	if err != nil {
		t.Fatalf("Load AnkerLark from env: %v", err)
	}
	if !envCfg.AnkerLarkEnabled ||
		envCfg.AnkerLarkBin != "/opt/bin/lark-cli" ||
		envCfg.AnkerLarkProfile != "personal" ||
		envCfg.AnkerLarkOwnerIDs != "ou_1,ou_2" ||
		envCfg.AnkerLarkFilterMode != "audio_only" ||
		envCfg.AnkerLarkPollInterval != 2*time.Minute ||
		envCfg.AnkerLarkCommandTimeout != 45*time.Second ||
		envCfg.AnkerLarkMaxFileBytes != 104857600 {
		t.Fatalf("unexpected env AnkerLark config: %+v", envCfg)
	}

	flagCfg, err := Load([]string{
		"--anker-lark-enabled=false",
		"--anker-lark-bin", "/usr/local/bin/lark-cli",
		"--anker-lark-profile", "work",
		"--anker-lark-owner-ids", "me",
		"--anker-lark-filter-mode", "all",
		"--anker-lark-poll-interval", "10m",
		"--anker-lark-command-timeout", "15s",
		"--anker-lark-max-file-bytes", "67108864",
	}, baseEnv(map[string]string{
		"HEARD_ANKER_LARK_ENABLED": "true",
		"HEARD_ANKER_LARK_BIN":     "/opt/bin/lark-cli",
	}))
	if err != nil {
		t.Fatalf("Load AnkerLark flags: %v", err)
	}
	if flagCfg.AnkerLarkEnabled ||
		flagCfg.AnkerLarkBin != "/usr/local/bin/lark-cli" ||
		flagCfg.AnkerLarkProfile != "work" ||
		flagCfg.AnkerLarkOwnerIDs != "me" ||
		flagCfg.AnkerLarkFilterMode != "all" ||
		flagCfg.AnkerLarkPollInterval != 10*time.Minute ||
		flagCfg.AnkerLarkCommandTimeout != 15*time.Second ||
		flagCfg.AnkerLarkMaxFileBytes != 67108864 {
		t.Fatalf("flags did not override env: %+v", flagCfg)
	}

	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "invalid enabled bool", env: map[string]string{"HEARD_ANKER_LARK_ENABLED": "nope"}},
		{name: "invalid filter mode", env: map[string]string{"HEARD_ANKER_LARK_FILTER_MODE": "video"}},
		{name: "invalid poll interval syntax", env: map[string]string{"HEARD_ANKER_LARK_POLL_INTERVAL": "bad"}},
		{name: "zero poll interval", env: map[string]string{"HEARD_ANKER_LARK_POLL_INTERVAL": "0s"}},
		{name: "negative command timeout", env: map[string]string{"HEARD_ANKER_LARK_COMMAND_TIMEOUT": "-5s"}},
		{name: "invalid command timeout syntax", env: map[string]string{"HEARD_ANKER_LARK_COMMAND_TIMEOUT": "nope"}},
		{name: "invalid max file bytes syntax", env: map[string]string{"HEARD_ANKER_LARK_MAX_FILE_BYTES": "big"}},
		{name: "zero max file bytes", env: map[string]string{"HEARD_ANKER_LARK_MAX_FILE_BYTES": "0"}},
		{name: "oversized max file bytes", env: map[string]string{"HEARD_ANKER_LARK_MAX_FILE_BYTES": "536870913"}},
		{name: "empty bin flag", args: []string{"--anker-lark-bin", "   "}},
		{name: "empty owner ids flag", args: []string{"--anker-lark-owner-ids", "   "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(tc.args, baseEnv(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
