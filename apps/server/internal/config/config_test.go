package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadRequiresAuthTokenOnNonLoopbackAndAllowsLoopbackZeroConfig(t *testing.T) {
	// Loopback default (127.0.0.1:4327) allows empty auth_token (auto-generated at startup).
	cfg, err := Load(nil, func(string) string { return "" })
	if err != nil {
		t.Fatalf("expected loopback empty auth_token to succeed, got: %v", err)
	}
	if cfg.AuthToken != "" {
		t.Fatalf("expected empty AuthToken before EnsureLoopbackAuthToken, got %q", cfg.AuthToken)
	}

	// Non-loopback without auth_token MUST fail fast.
	for _, listen := range []string{"0.0.0.0:4327", "[::]:4327", "100.64.0.1:4327"} {
		_, err := Load([]string{"--listen", listen}, func(string) string { return "" })
		if err == nil || !strings.Contains(err.Error(), "HEARD_AUTH_TOKEN") {
			t.Fatalf("listen=%s expected HEARD_AUTH_TOKEN error, got %v", listen, err)
		}
	}

	// Loopback auto-token generation creates 0600 file and reuses it across restarts.
	dataDir := t.TempDir()
	tok1, path1, created1, err := EnsureLoopbackAuthToken(dataDir)
	if err != nil {
		t.Fatalf("EnsureLoopbackAuthToken create: %v", err)
	}
	if !created1 || len(tok1) < 32 {
		t.Fatalf("unexpected created token: created=%v len=%d", created1, len(tok1))
	}
	tok2, path2, created2, err := EnsureLoopbackAuthToken(dataDir)
	if err != nil {
		t.Fatalf("EnsureLoopbackAuthToken reuse: %v", err)
	}
	if created2 || tok2 != tok1 || path2 != path1 {
		t.Fatalf("expected reused token (%q, %q), got (created=%v, %q, %q)", tok1, path1, created2, tok2, path2)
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
	if defCfg.CorrectionActive() {
		t.Fatal("expected CorrectionActive default false when LLM is unconfigured")
	}
	if defCfg.CorrectionMaxWindowTokens != DefaultCorrectionMaxWindowTokens {
		t.Fatalf("CorrectionMaxWindowTokens = %d, want %d", defCfg.CorrectionMaxWindowTokens, DefaultCorrectionMaxWindowTokens)
	}

	// Configuring LLM automatically enables correction and inherits credentials.
	autoWithLLM, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL": "https://llm.example.com/v1",
		"HEARD_LLM_API_KEY":  "llm-key",
		"HEARD_LLM_MODEL":    "gpt-4o-mini",
	}))
	if err != nil {
		t.Fatalf("Load auto-on correction with LLM: %v", err)
	}
	if !autoWithLLM.CorrectionActive() ||
		autoWithLLM.CorrectionBaseURL != "https://llm.example.com/v1" ||
		autoWithLLM.CorrectionAPIKey != "llm-key" ||
		autoWithLLM.CorrectionModel != "gpt-4o-mini" {
		t.Fatalf("expected correction auto-enabled with LLM: %+v", autoWithLLM)
	}

	// Explicit correction.enabled=false disables correction even when LLM is configured.
	explicitOff, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":       "https://llm.example.com/v1",
		"HEARD_LLM_API_KEY":        "llm-key",
		"HEARD_LLM_MODEL":          "gpt-4o-mini",
		"HEARD_CORRECTION_ENABLED": "false",
	}))
	if err != nil {
		t.Fatalf("Load explicit-off correction: %v", err)
	}
	if explicitOff.CorrectionActive() {
		t.Fatal("expected CorrectionActive false when HEARD_CORRECTION_ENABLED=false")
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
	if !inherited.CorrectionActive() ||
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
	if !overridden.CorrectionActive() ||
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
	if !standalone.CorrectionActive() || standalone.LLMEnabled() {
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
				CorrectionEnabled: new(true),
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
		defCfg.PlaudTokenFile != filepath.Join(DefaultDataDir, "plaud-tokens.json") {
		t.Fatalf("unexpected plaud defaults: %+v", defCfg)
	}

	cfg, err := Load([]string{"--plaud-enabled", "--plaud-poll-interval", "2m"}, baseEnv(map[string]string{
		"HEARD_DATA_DIR":            "/var/lib/heard",
		"HEARD_PLAUD_API_BASE":      "https://platform.plaud.cn/developer/api",
		"HEARD_PLAUD_READ_API_BASE": "https://mcp.plaud.cn",
		"HEARD_PLAUD_REFRESH_URL":   "https://mcp.plaud.cn/token",
		"HEARD_PLAUD_CLIENT_ID":     "cid-1",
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
		defCfg.AnkerLarkCommandTimeout != DefaultAnkerLarkCommandTimeout {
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
		envCfg.AnkerLarkCommandTimeout != 45*time.Second {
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
		flagCfg.AnkerLarkCommandTimeout != 15*time.Second {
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

func TestZeroChoiceLinkageRules(t *testing.T) {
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

	// 1. Top-level local_infer takes priority over cloud ASR without requiring asr.provider.
	liCfg, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LOCAL_INFER_URL":     "http://100.64.0.10:8090/v1/",
		"HEARD_LOCAL_INFER_API_KEY": "mac-secret",
	}))
	if err != nil {
		t.Fatalf("Load local_infer: %v", err)
	}
	if liCfg.EffectiveASRProvider() != "local_infer" || !liCfg.PipelineEnabled() || liCfg.NormalizedLocalInferURL() != "http://100.64.0.10:8090" {
		t.Fatalf("unexpected local_infer cfg: %+v", liCfg)
	}

	// 2. Cloud ASR auto-infers deepgram vs openai_compat without asr.provider.
	dgCfg, err := Load(nil, baseEnv(map[string]string{
		"HEARD_ASR_BASE_URL": "https://api.deepgram.com",
		"HEARD_ASR_API_KEY":  "dg-key",
		"HEARD_ASR_MODEL":    "nova-3",
	}))
	if err != nil {
		t.Fatalf("Load inferred deepgram: %v", err)
	}
	if dgCfg.EffectiveASRProvider() != "deepgram" {
		t.Fatalf("EffectiveASRProvider = %q, want deepgram", dgCfg.EffectiveASRProvider())
	}

	oaCfg, err := Load(nil, baseEnv(map[string]string{
		"HEARD_ASR_BASE_URL":        "https://api.openai.com/v1",
		"HEARD_ASR_API_KEY":         "oa-key",
		"HEARD_ASR_MODEL":           "gpt-4o-transcribe-diarize",
		"HEARD_ASR_RESPONSE_FORMAT": "diarized_json",
		"HEARD_ASR_TIMEOUT":         "10m",
	}))
	if err != nil {
		t.Fatalf("Load inferred openai_compat: %v", err)
	}
	if oaCfg.EffectiveASRProvider() != "openai_compat" || oaCfg.ASRResponseFormat != "diarized_json" || oaCfg.ASRTimeout != 10*time.Minute {
		t.Fatalf("unexpected inferred openai_compat: %+v", oaCfg)
	}

	// 3. Embedding inherits llm.base_url and llm.api_key when only embedding.model is set.
	embInherit, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":    "https://api.openai.com/v1",
		"HEARD_LLM_API_KEY":     "sk-shared",
		"HEARD_LLM_MODEL":       "gpt-4o-mini",
		"HEARD_EMBEDDING_MODEL": "text-embedding-3-small",
	}))
	if err != nil {
		t.Fatalf("Load embedding inherit: %v", err)
	}
	if !embInherit.EmbeddingEnabled() || embInherit.EmbeddingBaseURL != "https://api.openai.com/v1" || embInherit.EmbeddingAPIKey != "sk-shared" {
		t.Fatalf("embedding did not inherit llm credentials: %+v", embInherit)
	}

	// Cross-origin embedding base_url must NOT inherit llm.api_key.
	if _, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":       "https://api.openai.com/v1",
		"HEARD_LLM_API_KEY":        "sk-shared",
		"HEARD_LLM_MODEL":          "gpt-4o-mini",
		"HEARD_EMBEDDING_BASE_URL": "https://other.example.com/v1",
		"HEARD_EMBEDDING_MODEL":    "text-embedding-3-small",
	})); err == nil {
		t.Fatal("expected error for cross-origin embedding URL without explicit API key")
	}

	// 4. Timezone precedence: HEARD_TIMEZONE > TZ, invalid timezone rejected.
	tzCfg, err := Load(nil, baseEnv(map[string]string{
		"TZ":             "America/New_York",
		"HEARD_TIMEZONE": "Asia/Shanghai",
	}))
	if err != nil {
		t.Fatalf("Load timezone: %v", err)
	}
	if tzCfg.Timezone != "Asia/Shanghai" {
		t.Fatalf("Timezone = %q, want Asia/Shanghai", tzCfg.Timezone)
	}
	if _, err := tzCfg.Location(); err != nil {
		t.Fatalf("Location(): %v", err)
	}
	if _, err := Load(nil, baseEnv(map[string]string{"HEARD_TIMEZONE": "Invalid/Zone_999"})); err == nil {
		t.Fatal("expected invalid timezone error")
	}
}

func TestEnsureLoopbackAuthTokenConcurrentAndSymlinkSafe(t *testing.T) {
	dataDir := t.TempDir()
	const workers = 16
	start := make(chan struct{})
	tokens := make([]string, workers)
	created := make([]bool, workers)
	errs := make([]error, workers)

	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() {
			<-start
			tok, _, wasCreated, err := EnsureLoopbackAuthToken(dataDir)
			tokens[i] = tok
			created[i] = wasCreated
			errs[i] = err
		})
	}
	close(start)
	wg.Wait()

	createdCount := 0
	for i := range workers {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if tokens[i] == "" || tokens[i] != tokens[0] {
			t.Fatalf("worker %d token mismatch: got %q, want %q", i, tokens[i], tokens[0])
		}
		if created[i] {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("createdCount = %d, want exactly 1", createdCount)
	}

	tokenPath := filepath.Join(dataDir, "auth_token")
	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(tokenPath)
		if err != nil {
			t.Fatalf("Lstat auth_token: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("auth_token perm = %04o, want 0600", fi.Mode().Perm())
		}

		// Wide permissions on existing token file are tightened back to 0600.
		if err := os.Chmod(tokenPath, 0o644); err != nil {
			t.Fatalf("chmod 0644: %v", err)
		}
		tokAgain, _, createdAgain, err := EnsureLoopbackAuthToken(dataDir)
		if err != nil || createdAgain || tokAgain != tokens[0] {
			t.Fatalf("re-read after chmod: tok=%q created=%v err=%v", tokAgain, createdAgain, err)
		}
		fi2, err := os.Lstat(tokenPath)
		if err != nil || fi2.Mode().Perm() != 0o600 {
			t.Fatalf("expected tightened perm 0600, got %04o err=%v", fi2.Mode().Perm(), err)
		}

		// Symlink at <data-dir>/auth_token must be rejected without following.
		symDir := t.TempDir()
		target := filepath.Join(t.TempDir(), "secret-target")
		if err := os.WriteFile(target, []byte("do-not-read-or-overwrite\n"), 0o600); err != nil {
			t.Fatalf("write symlink target: %v", err)
		}
		if err := os.Symlink(target, filepath.Join(symDir, "auth_token")); err != nil {
			t.Fatalf("os.Symlink: %v", err)
		}
		if _, _, _, err := EnsureLoopbackAuthToken(symDir); err == nil {
			t.Fatal("expected EnsureLoopbackAuthToken to reject symlink auth_token")
		}
		rawTarget, err := os.ReadFile(target)
		if err != nil || string(rawTarget) != "do-not-read-or-overwrite\n" {
			t.Fatalf("symlink target modified or unreadable: %q err=%v", string(rawTarget), err)
		}
	}
}

func TestEnsureLoopbackAuthTokenPublishErrorFailsWithoutFallback(t *testing.T) {
	dataDir := t.TempDir()
	origPublish := publishTokenFileFn
	sentinel := errors.New("simulated publish failure")
	publishTokenFileFn = func(tmpPath, tokenPath string) error {
		return sentinel
	}
	t.Cleanup(func() {
		publishTokenFileFn = origPublish
	})

	if _, _, _, err := EnsureLoopbackAuthToken(dataDir); !errors.Is(err, sentinel) {
		t.Fatalf("EnsureLoopbackAuthToken err = %v, want %v", err, sentinel)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected clean dataDir after publish failure, found %d entries", len(entries))
	}
}

func TestDataDirExplicitTrackingAndUserLoopbackDataDir(t *testing.T) {
	emptyEnv := func(string) (string, bool) { return "", false }

	defaultCfg, err := LoadLookup(nil, emptyEnv)
	if err != nil {
		t.Fatalf("LoadLookup default: %v", err)
	}
	if defaultCfg.DataDirExplicit {
		t.Fatalf("default config should have DataDirExplicit=false, got true (DataDir=%q)", defaultCfg.DataDir)
	}

	flagCfg, err := LoadLookup([]string{"--data-dir", t.TempDir()}, emptyEnv)
	if err != nil {
		t.Fatalf("LoadLookup --data-dir: %v", err)
	}
	if !flagCfg.DataDirExplicit {
		t.Fatal("expected DataDirExplicit=true when --data-dir flag is set")
	}

	envCfg, err := LoadLookup(nil, func(k string) (string, bool) {
		if k == "HEARD_DATA_DIR" {
			return t.TempDir(), true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadLookup HEARD_DATA_DIR: %v", err)
	}
	if !envCfg.DataDirExplicit {
		t.Fatal("expected DataDirExplicit=true when HEARD_DATA_DIR is set")
	}

	defaultEnvCfg, err := LoadLookup(nil, func(k string) (string, bool) {
		if k == "HEARD_DEFAULT_DATA_DIR" {
			return t.TempDir(), true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("LoadLookup HEARD_DEFAULT_DATA_DIR: %v", err)
	}
	if !defaultEnvCfg.DataDirExplicit {
		t.Fatal("expected DataDirExplicit=true when HEARD_DEFAULT_DATA_DIR is set")
	}

	yamlPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(yamlPath, []byte("server:\n  data_dir: "+t.TempDir()+"\n"), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	yamlCfg, err := LoadLookup([]string{"--config", yamlPath}, emptyEnv)
	if err != nil {
		t.Fatalf("LoadLookup yaml server.data_dir: %v", err)
	}
	if !yamlCfg.DataDirExplicit {
		t.Fatal("expected DataDirExplicit=true when server.data_dir is set in YAML")
	}

	// Verify platform user-level discovery paths match apps/recorder's default_local_server_data_dir().
	macDir, ok := userLoopbackDataDirForOS("darwin", func(k string) (string, bool) {
		if k == "HOME" {
			return "/Users/alice", true
		}
		return "", false
	})
	if !ok || macDir != filepath.Join("/Users/alice", "Library", "Application Support", "heard") {
		t.Fatalf("darwin user dir = (%q, %v)", macDir, ok)
	}
	linuxDir, ok := userLoopbackDataDirForOS("linux", func(k string) (string, bool) {
		if k == "HOME" {
			return "/home/alice", true
		}
		return "", false
	})
	if !ok || linuxDir != filepath.Join("/home/alice", ".local", "share", "heard") {
		t.Fatalf("linux user dir = (%q, %v)", linuxDir, ok)
	}
	winDir, ok := userLoopbackDataDirForOS("windows", func(k string) (string, bool) {
		if k == "APPDATA" {
			return `C:\Users\alice\AppData\Roaming`, true
		}
		return "", false
	})
	if !ok || winDir != filepath.Join(`C:\Users\alice\AppData\Roaming`, "heard") {
		t.Fatalf("windows APPDATA dir = (%q, %v)", winDir, ok)
	}
}

func TestMirrorLoopbackAuthTokenAtomicUpdateAndSafety(t *testing.T) {
	primaryDir := t.TempDir()
	mirrorDir := filepath.Join(t.TempDir(), "user-heard")

	tok1, _, _, err := EnsureLoopbackAuthToken(primaryDir)
	if err != nil {
		t.Fatalf("EnsureLoopbackAuthToken: %v", err)
	}

	// First mirror writes the token atomically with 0600 permissions.
	mirrorPath, mirrored, err := MirrorLoopbackAuthToken(tok1, primaryDir, mirrorDir)
	if err != nil || !mirrored {
		t.Fatalf("MirrorLoopbackAuthToken(first) = (%q, %v, %v), want mirrored=true err=nil", mirrorPath, mirrored, err)
	}
	got, err := readVerifiedTokenFile(mirrorPath)
	if err != nil || got != tok1 {
		t.Fatalf("readVerifiedTokenFile(mirror) = (%q, %v), want %q", got, err, tok1)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Lstat(mirrorPath)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("mirror perm = %04o err=%v, want 0600", fi.Mode().Perm(), err)
		}
	}

	// Second mirror with identical token is an idempotent no-op.
	_, mirroredAgain, err := MirrorLoopbackAuthToken(tok1, primaryDir, mirrorDir)
	if err != nil || mirroredAgain {
		t.Fatalf("MirrorLoopbackAuthToken(idempotent) = (mirrored=%v, err=%v), want (false, nil)", mirroredAgain, err)
	}

	// Mirroring a new token atomically updates the mirrored file.
	tok2 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	_, mirroredUpdated, err := MirrorLoopbackAuthToken(tok2, primaryDir, mirrorDir)
	if err != nil || !mirroredUpdated {
		t.Fatalf("MirrorLoopbackAuthToken(update) = (mirrored=%v, err=%v), want (true, nil)", mirroredUpdated, err)
	}
	got2, err := readVerifiedTokenFile(mirrorPath)
	if err != nil || got2 != tok2 {
		t.Fatalf("readVerifiedTokenFile(updated mirror) = (%q, %v), want %q", got2, err, tok2)
	}

	// Same directory is a no-op.
	_, sameMirrored, err := MirrorLoopbackAuthToken(tok1, primaryDir, primaryDir)
	if err != nil || sameMirrored {
		t.Fatalf("MirrorLoopbackAuthToken(same dir) = (mirrored=%v, err=%v), want (false, nil)", sameMirrored, err)
	}

	if runtime.GOOS != "windows" {
		// Reject symlink at mirror target.
		symMirrorDir := t.TempDir()
		secretTarget := filepath.Join(t.TempDir(), "do-not-touch")
		if err := os.WriteFile(secretTarget, []byte("keep\n"), 0o600); err != nil {
			t.Fatalf("write secretTarget: %v", err)
		}
		if err := os.Symlink(secretTarget, filepath.Join(symMirrorDir, "auth_token")); err != nil {
			t.Fatalf("Symlink: %v", err)
		}
		if _, _, err := MirrorLoopbackAuthToken(tok1, primaryDir, symMirrorDir); err == nil {
			t.Fatal("expected MirrorLoopbackAuthToken to reject symlink auth_token")
		}
		raw, _ := os.ReadFile(secretTarget)
		if string(raw) != "keep\n" {
			t.Fatalf("symlink target modified: %q", string(raw))
		}

		// Reject symlinked mirror directory itself.
		realDir := t.TempDir()
		linkDir := filepath.Join(t.TempDir(), "heard-link")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatalf("Symlink dir: %v", err)
		}
		if _, _, err := MirrorLoopbackAuthToken(tok1, primaryDir, linkDir); err == nil {
			t.Fatal("expected MirrorLoopbackAuthToken to reject symlink mirror directory")
		}
	}
}

func TestLoadLLMAndCorrectionParamsEnvFlagsInheritanceAndValidation(t *testing.T) {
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

	// 1. Correction inherits all new LLM params when unset.
	inherited, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":              "https://api.openai.com/v1",
		"HEARD_LLM_API_KEY":               "sk-llm",
		"HEARD_LLM_MODEL":                 "gpt-6.1-terra",
		"HEARD_LLM_REASONING_EFFORT":      "MEDIUM",
		"HEARD_LLM_TEMPERATURE":           "omit",
		"HEARD_LLM_TOP_P":                 "0.9",
		"HEARD_LLM_MAX_COMPLETION_TOKENS": "8192",
		"HEARD_LLM_SEED":                  "0",
		"HEARD_LLM_TIMEOUT":               "8m",
	}))
	if err != nil {
		t.Fatalf("Load inherited LLM params: %v", err)
	}
	if inherited.EffectiveLLMReasoningEffort() != "medium" || inherited.EffectiveCorrectionReasoningEffort() != "medium" {
		t.Fatalf("reasoning_effort mismatch: llm=%q corr=%q", inherited.EffectiveLLMReasoningEffort(), inherited.EffectiveCorrectionReasoningEffort())
	}
	if !inherited.EffectiveLLMTemperature().Set || !inherited.EffectiveLLMTemperature().Omit ||
		!inherited.EffectiveCorrectionTemperature().Set || !inherited.EffectiveCorrectionTemperature().Omit {
		t.Fatalf("temperature omit inheritance mismatch: llm=%+v corr=%+v", inherited.EffectiveLLMTemperature(), inherited.EffectiveCorrectionTemperature())
	}
	if p := inherited.EffectiveCorrectionTopP().FloatPtr(); p == nil || *p != 0.9 {
		t.Fatalf("top_p inheritance mismatch: %+v", inherited.EffectiveCorrectionTopP())
	}
	if inherited.EffectiveLLMMaxCompletionTokens() != 8192 || inherited.EffectiveCorrectionMaxCompletionTokens() != 8192 || inherited.EffectiveCorrectionMaxTokens() != 0 {
		t.Fatalf("max_completion_tokens inheritance mismatch: llm=%d corr=%d corrMaxTok=%d",
			inherited.EffectiveLLMMaxCompletionTokens(), inherited.EffectiveCorrectionMaxCompletionTokens(), inherited.EffectiveCorrectionMaxTokens())
	}
	if s := inherited.EffectiveCorrectionSeed().IntPtr(); s == nil || *s != 0 {
		t.Fatalf("seed=0 inheritance mismatch: %+v", inherited.EffectiveCorrectionSeed())
	}
	if inherited.EffectiveLLMTimeout() != 8*time.Minute || inherited.EffectiveCorrectionTimeout() != 8*time.Minute {
		t.Fatalf("timeout inheritance mismatch: llm=%v corr=%v", inherited.EffectiveLLMTimeout(), inherited.EffectiveCorrectionTimeout())
	}

	// 2. Correction overrides with explicit values, "omit", 0 token cap, max_tokens switch, and 0s timeout via env + CLI flags.
	overridden, err := Load([]string{
		"--llm-correct-reasoning-effort", "omit",
		"--llm-correct-temperature", "0",
		"--llm-correct-top-p", "omit",
		"--llm-correct-max-tokens", "2048",
		"--llm-correct-seed", "omit",
		"--llm-correct-timeout", "0s",
	}, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":              "https://api.openai.com/v1",
		"HEARD_LLM_API_KEY":               "sk-llm",
		"HEARD_LLM_MODEL":                 "gpt-6.1-terra",
		"HEARD_LLM_REASONING_EFFORT":      "high",
		"HEARD_LLM_TEMPERATURE":           "0.4",
		"HEARD_LLM_TOP_P":                 "0.8",
		"HEARD_LLM_MAX_COMPLETION_TOKENS": "8192",
		"HEARD_LLM_SEED":                  "42",
		"HEARD_LLM_TIMEOUT":               "10m",
		"HEARD_LLM_CORRECT_MODEL":         "gpt-4o-mini",
	}))
	if err != nil {
		t.Fatalf("Load overridden correction params: %v", err)
	}
	if overridden.EffectiveLLMReasoningEffort() != "high" || overridden.EffectiveCorrectionReasoningEffort() != "" {
		t.Fatalf("correction omit reasoning_effort failed: llm=%q corr=%q", overridden.EffectiveLLMReasoningEffort(), overridden.EffectiveCorrectionReasoningEffort())
	}
	if tp := overridden.EffectiveCorrectionTemperature().FloatPtr(); tp == nil || *tp != 0 {
		t.Fatalf("correction explicit temperature=0 failed: %+v", overridden.EffectiveCorrectionTemperature())
	}
	if overridden.EffectiveCorrectionTopP().FloatPtr() != nil || !overridden.EffectiveCorrectionTopP().Omit {
		t.Fatalf("correction omit top_p failed: %+v", overridden.EffectiveCorrectionTopP())
	}
	if overridden.EffectiveCorrectionMaxCompletionTokens() != 0 || overridden.EffectiveCorrectionMaxTokens() != 2048 {
		t.Fatalf("correction switch to max_tokens failed: max_completion=%d max_tokens=%d",
			overridden.EffectiveCorrectionMaxCompletionTokens(), overridden.EffectiveCorrectionMaxTokens())
	}
	if overridden.EffectiveCorrectionSeed().IntPtr() != nil || !overridden.EffectiveCorrectionSeed().Omit {
		t.Fatalf("correction omit seed failed: %+v", overridden.EffectiveCorrectionSeed())
	}
	if overridden.EffectiveCorrectionTimeout() != 0 || overridden.EffectiveLLMTimeout() != 10*time.Minute {
		t.Fatalf("correction 0s timeout override failed: llm=%v corr=%v", overridden.EffectiveLLMTimeout(), overridden.EffectiveCorrectionTimeout())
	}

	// 3. Explicit correction max_completion_tokens=0 clears inherited cap.
	clearedCap, err := Load(nil, baseEnv(map[string]string{
		"HEARD_LLM_BASE_URL":                      "https://api.openai.com/v1",
		"HEARD_LLM_API_KEY":                       "sk-llm",
		"HEARD_LLM_MODEL":                         "gpt-6.1-terra",
		"HEARD_LLM_MAX_COMPLETION_TOKENS":         "4096",
		"HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS": "0",
		"HEARD_LLM_CORRECT_REASONING_EFFORT":      "none",
	}))
	if err != nil {
		t.Fatalf("Load clearedCap: %v", err)
	}
	if clearedCap.EffectiveLLMMaxCompletionTokens() != 4096 || clearedCap.EffectiveCorrectionMaxCompletionTokens() != 0 {
		t.Fatalf("clearedCap mismatch: llm=%d corr=%d", clearedCap.EffectiveLLMMaxCompletionTokens(), clearedCap.EffectiveCorrectionMaxCompletionTokens())
	}
	if clearedCap.EffectiveCorrectionReasoningEffort() != "none" {
		t.Fatalf("correction reasoning_effort = %q, want none", clearedCap.EffectiveCorrectionReasoningEffort())
	}

	// 4. All valid reasoning_effort values accepted.
	for _, eff := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "omit", "default"} {
		if _, err := Load(nil, baseEnv(map[string]string{
			"HEARD_LLM_REASONING_EFFORT":         eff,
			"HEARD_LLM_CORRECT_REASONING_EFFORT": eff,
		})); err != nil {
			t.Fatalf("expected reasoning_effort=%q to be valid, got %v", eff, err)
		}
	}

	// 5. Validation failures.
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "invalid llm reasoning_effort", env: map[string]string{"HEARD_LLM_REASONING_EFFORT": "ultra"}},
		{name: "invalid corr reasoning_effort", env: map[string]string{"HEARD_LLM_CORRECT_REASONING_EFFORT": "ultra"}},
		{name: "invalid llm temperature syntax", env: map[string]string{"HEARD_LLM_TEMPERATURE": "warm"}},
		{name: "llm temperature > 2", env: map[string]string{"HEARD_LLM_TEMPERATURE": "2.5"}},
		{name: "llm temperature < 0", env: map[string]string{"HEARD_LLM_TEMPERATURE": "-0.1"}},
		{name: "corr temperature flag invalid", args: []string{"--llm-correct-temperature", "bad"}},
		{name: "llm top_p > 1", env: map[string]string{"HEARD_LLM_TOP_P": "1.2"}},
		{name: "corr top_p < 0", env: map[string]string{"HEARD_LLM_CORRECT_TOP_P": "-0.2"}},
		{name: "negative llm max_completion_tokens", env: map[string]string{"HEARD_LLM_MAX_COMPLETION_TOKENS": "-1"}},
		{name: "negative llm max_tokens", env: map[string]string{"HEARD_LLM_MAX_TOKENS": "-1"}},
		{name: "both llm max_completion_tokens and max_tokens", env: map[string]string{"HEARD_LLM_MAX_COMPLETION_TOKENS": "1024", "HEARD_LLM_MAX_TOKENS": "512"}},
		{name: "both corr max_completion_tokens and max_tokens", env: map[string]string{"HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS": "1024", "HEARD_LLM_CORRECT_MAX_TOKENS": "512"}},
		{name: "invalid llm seed", env: map[string]string{"HEARD_LLM_SEED": "not-int"}},
		{name: "invalid corr seed flag", args: []string{"--llm-correct-seed", "1.5"}},
		{name: "negative llm timeout", env: map[string]string{"HEARD_LLM_TIMEOUT": "-1s"}},
		{name: "invalid corr timeout", env: map[string]string{"HEARD_LLM_CORRECT_TIMEOUT": "forever"}},
		{name: "negative corr timeout flag", args: []string{"--llm-correct-timeout", "-5s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(tc.args, baseEnv(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestLoadCorrectionAudioGroundedAndModeConfig(t *testing.T) {
	baseEnv := func(extra map[string]string) func(string) string {
		m := map[string]string{
			"HEARD_AUTH_TOKEN":   "tok",
			"HEARD_LLM_BASE_URL": "https://api.example.com/v1",
			"HEARD_LLM_API_KEY":  "sk-llm",
			"HEARD_LLM_MODEL":    "gemini-2.5-pro",
		}
		for k, v := range extra {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}

	// 1. Defaults: audio_grounded=false, audio_mode=auto.
	defCfg, err := Load(nil, baseEnv(nil))
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if defCfg.CorrectionAudioGrounded {
		t.Fatal("default CorrectionAudioGrounded = true, want false")
	}
	if defCfg.CorrectionAudioMode != "auto" || defCfg.EffectiveCorrectionAudioMode() != "auto" {
		t.Fatalf("default CorrectionAudioMode = %q, want auto", defCfg.CorrectionAudioMode)
	}

	// 2. Env overrides and case normalization.
	envCfg, err := Load(nil, baseEnv(map[string]string{
		"HEARD_CORRECTION_AUDIO_GROUNDED": "true",
		"HEARD_CORRECTION_AUDIO_MODE":     "  MANUAL ",
	}))
	if err != nil {
		t.Fatalf("Load env audio correction: %v", err)
	}
	if !envCfg.CorrectionAudioGrounded {
		t.Fatal("expected CorrectionAudioGrounded=true from env")
	}
	if envCfg.CorrectionAudioMode != "manual" || envCfg.EffectiveCorrectionAudioMode() != "manual" {
		t.Fatalf("CorrectionAudioMode = %q, want manual", envCfg.CorrectionAudioMode)
	}

	// 3. CLI flags override env.
	cliCfg, err := Load(
		[]string{"--correction-audio-grounded=false", "--correction-audio-mode=auto"},
		baseEnv(map[string]string{
			"HEARD_CORRECTION_AUDIO_GROUNDED": "true",
			"HEARD_CORRECTION_AUDIO_MODE":     "manual",
		}),
	)
	if err != nil {
		t.Fatalf("Load CLI override: %v", err)
	}
	if cliCfg.CorrectionAudioGrounded {
		t.Fatal("expected CLI --correction-audio-grounded=false to override env")
	}
	if cliCfg.CorrectionAudioMode != "auto" {
		t.Fatalf("expected CLI --correction-audio-mode=auto to override env, got %q", cliCfg.CorrectionAudioMode)
	}

	// 4. Validation rejects invalid audio_mode and invalid audio_grounded bool.
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "invalid env audio_mode", env: map[string]string{"HEARD_CORRECTION_AUDIO_MODE": "always"}},
		{name: "invalid flag audio_mode", args: []string{"--correction-audio-mode", "on_demand"}},
		{name: "invalid env audio_grounded", env: map[string]string{"HEARD_CORRECTION_AUDIO_GROUNDED": "maybe"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(tc.args, baseEnv(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestSeedASRConfigEnvFlagsAndValidation(t *testing.T) {
	dataDir := t.TempDir()
	envWith := func(extra map[string]string) func(string) string {
		m := map[string]string{
			"HEARD_AUTH_TOKEN": "tok",
			"HEARD_DATA_DIR":   dataDir,
		}
		for k, v := range extra {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}

	// Auto-inference from HEARD_ASR_SEED_API_KEY alone.
	inferred, err := Load(nil, envWith(map[string]string{
		"HEARD_ASR_SEED_API_KEY": "seed-key-1",
	}))
	if err != nil {
		t.Fatalf("Load inferred seed_asr: %v", err)
	}
	if inferred.EffectiveASRProvider() != "seed_asr" {
		t.Fatalf("EffectiveASRProvider = %q, want seed_asr", inferred.EffectiveASRProvider())
	}
	if inferred.ShouldAutoDiscoverLocalInfer() {
		t.Fatalf("ShouldAutoDiscoverLocalInfer = true, want false when seed_asr configured")
	}
	if inferred.EffectiveSeedASRBaseURL() != DefaultSeedASRBaseURL {
		t.Fatalf("EffectiveSeedASRBaseURL = %q, want %q", inferred.EffectiveSeedASRBaseURL(), DefaultSeedASRBaseURL)
	}
	if inferred.EffectiveSeedASRResourceID() != DefaultSeedASRResourceID {
		t.Fatalf("EffectiveSeedASRResourceID = %q, want %q", inferred.EffectiveSeedASRResourceID(), DefaultSeedASRResourceID)
	}
	if inferred.EffectiveSeedASRAPIKey() != "seed-key-1" {
		t.Fatalf("EffectiveSeedASRAPIKey mismatch")
	}

	// CLI flags override env vars cleanly.
	overridden, err := Load([]string{
		"--asr-provider", "seed_asr",
		"--asr-seed-api-key", "flag-key",
		"--asr-seed-resource-id", "volc.bigasr.auc_turbo",
		"--asr-seed-base-url", "https://seed-proxy.example.com/api/v3/auc/bigmodel",
		"--asr-seed-timeout", "12m",
	}, envWith(map[string]string{
		"HEARD_ASR_SEED_API_KEY":     "env-key",
		"HEARD_ASR_SEED_RESOURCE_ID": "volc.seedasr.auc",
		"HEARD_ASR_SEED_TIMEOUT":     "8m",
	}))
	if err != nil {
		t.Fatalf("Load overridden seed_asr: %v", err)
	}
	if overridden.EffectiveSeedASRAPIKey() != "flag-key" ||
		overridden.EffectiveSeedASRResourceID() != "volc.bigasr.auc_turbo" ||
		overridden.EffectiveSeedASRBaseURL() != "https://seed-proxy.example.com/api/v3/auc/bigmodel" ||
		overridden.EffectiveSeedASRTimeout() != 12*time.Minute {
		t.Fatalf("unexpected CLI overrides: %+v", overridden)
	}

	// Validation errors.
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{name: "missing seed_api_key", env: map[string]string{"HEARD_ASR_PROVIDER": "seed_asr"}},
		{name: "invalid seed_base_url", env: map[string]string{"HEARD_ASR_PROVIDER": "seed_asr", "HEARD_ASR_SEED_API_KEY": "k", "HEARD_ASR_SEED_BASE_URL": "ftp://bad"}},
		{name: "negative seed_timeout", env: map[string]string{"HEARD_ASR_PROVIDER": "seed_asr", "HEARD_ASR_SEED_API_KEY": "k", "HEARD_ASR_SEED_TIMEOUT": "-1s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(nil, envWith(tc.env)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestPipelineFieldSourcesAndLocks(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yamlContent := `
server:
  auth_token: "tok"
asr:
  seed_api_key: "yaml-seed-key"
llm:
  base_url: "https://yaml.example.com/v1"
  api_key: "yaml-llm-key"
  model: "gpt-4o-mini"
correction:
  audio_grounded: true
  audio_mode: "manual"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}

	env := map[string]string{
		"HEARD_CONFIG":        yamlPath,
		"HEARD_LLM_API_KEY":   "env-llm-key",
		"HEARD_LOCAL_INFER_URL": "http://127.0.0.1:8090",
	}
	cfg, err := LoadLookup([]string{"--asr-provider", "seed_asr"}, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadLookup: %v", err)
	}

	if cfg.FieldSource("asr_mode") != "env_locked" || !cfg.IsFieldLocked("asr_mode") {
		t.Fatalf("asr_mode source = %q, want env_locked", cfg.FieldSource("asr_mode"))
	}
	if cfg.FieldSource("llm.api_key") != "env_locked" || cfg.FieldSource("local_infer.url") != "env_locked" {
		t.Fatalf("expected env_locked on llm.api_key and local_infer.url")
	}
	if cfg.FieldSource("seed_asr.api_key") != "yaml" || cfg.IsFieldLocked("seed_asr.api_key") {
		t.Fatalf("seed_asr.api_key source = %q, want yaml", cfg.FieldSource("seed_asr.api_key"))
	}
	if cfg.FieldSource("correction.audio_grounded") != "yaml" || cfg.FieldSource("correction.audio_mode") != "yaml" {
		t.Fatalf("correction audio fields source = (%q, %q), want (yaml, yaml)",
			cfg.FieldSource("correction.audio_grounded"), cfg.FieldSource("correction.audio_mode"))
	}
	if cfg.FieldSource("seed_asr.resource_id") != "default" {
		t.Fatalf("seed_asr.resource_id source = %q, want default", cfg.FieldSource("seed_asr.resource_id"))
	}
	if cfg.RawCorrectionBaseURL != "" || cfg.RawCorrectionAPIKey != "" || cfg.RawCorrectionModel != "" {
		t.Fatalf("expected empty RawCorrection* when inherited from llm, got (%q, %q, %q)",
			cfg.RawCorrectionBaseURL, cfg.RawCorrectionAPIKey, cfg.RawCorrectionModel)
	}
}

func TestLocalInferMaxWindowDefaultsAndOverrides(t *testing.T) {
	// 1. Default is 10m (both via Load and zero-value EffectiveLocalInferMaxWindow).
	var zeroCfg Config
	if DefaultLocalInferMaxWindow != 10*time.Minute {
		t.Fatalf("DefaultLocalInferMaxWindow = %v, want 10m", DefaultLocalInferMaxWindow)
	}
	if got := zeroCfg.EffectiveLocalInferMaxWindow(); got != DefaultLocalInferMaxWindow {
		t.Fatalf("zeroCfg.EffectiveLocalInferMaxWindow() = %v, want 10m", got)
	}
	defCfg, err := Load(nil, nil)
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if defCfg.LocalInferMaxWindow != 10*time.Minute || defCfg.EffectiveLocalInferMaxWindow() != 10*time.Minute {
		t.Fatalf("default LocalInferMaxWindow = %v, want 10m", defCfg.LocalInferMaxWindow)
	}

	// 2. YAML override -> env override -> CLI flag override precedence.
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(yamlPath, []byte("local_infer:\n  max_window: \"12m\"\n"), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	yamlCfg, err := Load([]string{"--config", yamlPath}, nil)
	if err != nil {
		t.Fatalf("Load yaml: %v", err)
	}
	if yamlCfg.EffectiveLocalInferMaxWindow() != 12*time.Minute {
		t.Fatalf("yaml LocalInferMaxWindow = %v, want 12m", yamlCfg.EffectiveLocalInferMaxWindow())
	}

	envCfg, err := Load([]string{"--config", yamlPath}, func(k string) string {
		if k == "HEARD_LOCAL_INFER_MAX_WINDOW" {
			return "11m"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load env: %v", err)
	}
	if envCfg.EffectiveLocalInferMaxWindow() != 11*time.Minute {
		t.Fatalf("env LocalInferMaxWindow = %v, want 11m", envCfg.EffectiveLocalInferMaxWindow())
	}

	flagCfg, err := Load([]string{"--config", yamlPath, "--local-infer-max-window", "8m"}, func(k string) string {
		if k == "HEARD_LOCAL_INFER_MAX_WINDOW" {
			return "11m"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load flag: %v", err)
	}
	if flagCfg.EffectiveLocalInferMaxWindow() != 8*time.Minute {
		t.Fatalf("flag LocalInferMaxWindow = %v, want 8m", flagCfg.EffectiveLocalInferMaxWindow())
	}

	// 3. Negative duration rejected.
	if _, err := Load([]string{"--local-infer-max-window", "-1m"}, nil); err == nil {
		t.Fatal("expected negative --local-infer-max-window to fail validation")
	}

	// 4. EffectiveLocalInferASRTimeout defaults to 10m and honors explicit ASRTimeout override.
	var defaultTimeoutCfg Config
	if got := defaultTimeoutCfg.EffectiveLocalInferASRTimeout(); got != DefaultLocalInferASRTimeout {
		t.Fatalf("defaultTimeoutCfg.EffectiveLocalInferASRTimeout() = %v, want %v", got, DefaultLocalInferASRTimeout)
	}
	explicitTimeoutCfg := Config{ASRTimeout: 14 * time.Minute}
	if got := explicitTimeoutCfg.EffectiveLocalInferASRTimeout(); got != 14*time.Minute {
		t.Fatalf("explicitTimeoutCfg.EffectiveLocalInferASRTimeout() = %v, want 14m", got)
	}
}
