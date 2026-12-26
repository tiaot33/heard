package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
}

func writeTestConfigFile(t *testing.T, dir, name, content string, perm os.FileMode) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatalf("write config file %s: %v", path, err)
	}
	if err := os.Chmod(path, perm); err != nil {
		t.Fatalf("chmod config file %s: %v", path, err)
	}
	return path
}

func TestLoadFourLayerPrecedenceAndNoZeroClobber(t *testing.T) {
	dir := t.TempDir()
	yamlPath := writeTestConfigFile(t, dir, "config.yaml", `
server:
  listen_addr: "127.0.0.1:9001"
  data_dir: "/yaml/data"
  auth_token: "yaml-secret"
  max_upload_bytes: 2097152
inbox:
  poll_interval: "9s"
asr:
  provider: "openai_compat"
  base_url: "https://asr.yaml.test/v1"
  api_key: "yaml-asr-key"
  model: "whisper-yaml"
  language: "en"
llm:
  base_url: "https://llm.yaml.test/v1"
  api_key: "yaml-llm-key"
  model: "gpt-yaml"
correction:
  enabled: true
  max_window_tokens: 64000
pipeline:
  workers: 3
  lease_ttl: "8m"
  poll_interval: "4s"
pullsync:
  plaud:
    enabled: true
    poll_interval: "7m"
  anker_lark:
    enabled: true
    filter_mode: "audio_only"
    poll_interval: "6m"
    command_timeout: "45s"
`, 0o600)

	// Layer 1 (HEARD_DEFAULT_*) < Layer 2 (config.yaml) < Layer 3 (HEARD_*) < Layer 4 (CLI flags).
	// Unset CLI flags (e.g. --correction-enabled=false default, --plaud-enabled=false default,
	// --anker-lark-enabled=false default) must NOT clobber true/non-zero YAML values.
	env := map[string]string{
		"HEARD_DEFAULT_LISTEN_ADDR": "0.0.0.0:4327",
		"HEARD_DEFAULT_DATA_DIR":    "/container-default-data",
		"HEARD_CONFIG":              yamlPath,
		// Explicit env overrides YAML:
		"HEARD_LISTEN_ADDR":        "0.0.0.0:9002",
		"HEARD_PIPELINE_WORKERS":   "4",
		"HEARD_PLAUD_POLL_INTERVAL": "11m",
		// Empty env vars must NOT clobber YAML values:
		"HEARD_AUTH_TOKEN":                   "",
		"HEARD_CORRECTION_ENABLED":           "",
		"HEARD_CORRECTION_MAX_WINDOW_TOKENS": "   ",
		"HEARD_INBOX_POLL_INTERVAL":          "",
	}

	cfg, err := LoadLookup([]string{
		"--listen", "127.0.0.1:9003",
		"--pipeline-workers", "5",
	}, mapLookup(env))
	if err != nil {
		t.Fatalf("LoadLookup failed: %v", err)
	}

	if cfg.ConfigFile != filepath.Clean(yamlPath) {
		t.Fatalf("ConfigFile = %q, want %q", cfg.ConfigFile, filepath.Clean(yamlPath))
	}
	if cfg.ConfigFilePermissionsInsecure {
		t.Fatal("expected 0600 config file to be marked secure")
	}
	// Flag > Env > YAML > Defaults:
	if cfg.ListenAddr != "127.0.0.1:9003" {
		t.Errorf("ListenAddr = %q, want 127.0.0.1:9003 (flag)", cfg.ListenAddr)
	}
	if cfg.PipelineWorkers != 5 {
		t.Errorf("PipelineWorkers = %d, want 5 (flag)", cfg.PipelineWorkers)
	}
	// Env > YAML:
	if cfg.PlaudPollInterval != 11*time.Minute {
		t.Errorf("PlaudPollInterval = %v, want 11m (env)", cfg.PlaudPollInterval)
	}
	// YAML > HEARD_DEFAULT_* and NOT clobbered by empty env or unset CLI flags:
	if cfg.DataDir != "/yaml/data" {
		t.Errorf("DataDir = %q, want /yaml/data (yaml > HEARD_DEFAULT_DATA_DIR)", cfg.DataDir)
	}
	if cfg.InboxDir != filepath.Join("/yaml/data", "inbox") {
		t.Errorf("InboxDir = %q, want %q", cfg.InboxDir, filepath.Join("/yaml/data", "inbox"))
	}
	if cfg.PlaudTokenFile != filepath.Join("/yaml/data", "plaud-tokens.json") {
		t.Errorf("PlaudTokenFile = %q, want %q", cfg.PlaudTokenFile, filepath.Join("/yaml/data", "plaud-tokens.json"))
	}
	if cfg.AuthToken != "yaml-secret" {
		t.Errorf("AuthToken = %q, want yaml-secret", cfg.AuthToken)
	}
	if cfg.MaxUploadBytes != 2097152 {
		t.Errorf("MaxUploadBytes = %d, want 2097152", cfg.MaxUploadBytes)
	}
	if cfg.InboxPollInterval != 9*time.Second {
		t.Errorf("InboxPollInterval = %v, want 9s", cfg.InboxPollInterval)
	}
	if !cfg.CorrectionActive() || cfg.CorrectionMaxWindowTokens != 64000 {
		t.Errorf("Correction clobbered: active=%v max_window=%d", cfg.CorrectionActive(), cfg.CorrectionMaxWindowTokens)
	}
	if !cfg.PlaudEnabled {
		t.Errorf("Plaud clobbered: enabled=%v", cfg.PlaudEnabled)
	}
	if !cfg.AnkerLarkEnabled || cfg.AnkerLarkFilterMode != "audio_only" || cfg.AnkerLarkPollInterval != 6*time.Minute || cfg.AnkerLarkCommandTimeout != 45*time.Second {
		t.Errorf("AnkerLark clobbered: %+v", cfg)
	}
	if cfg.PipelineLeaseTTL != 8*time.Minute || cfg.PipelinePollInterval != 4*time.Second {
		t.Errorf("Pipeline durations clobbered: lease=%v poll=%v", cfg.PipelineLeaseTTL, cfg.PipelinePollInterval)
	}

	// Explicit --correction-enabled=false and --plaud-enabled=false flags MUST override YAML true.
	disabledCfg, err := LoadLookup([]string{
		"--config", yamlPath,
		"--correction-enabled=false",
		"--plaud-enabled=false",
	}, mapLookup(map[string]string{
		"HEARD_ANKER_LARK_ENABLED": "false",
	}))
	if err != nil {
		t.Fatalf("LoadLookup explicit disable failed: %v", err)
	}
	if disabledCfg.CorrectionActive() || disabledCfg.PlaudEnabled || disabledCfg.AnkerLarkEnabled {
		t.Fatalf("expected explicit false overrides to disable booleans: corr=%v plaud=%v anker=%v",
			disabledCfg.CorrectionActive(), disabledCfg.PlaudEnabled, disabledCfg.AnkerLarkEnabled)
	}
}

func TestLoadDockerDefaultEnvSitsBelowYAML(t *testing.T) {
	dataDir := t.TempDir()

	// Without config.yaml, HEARD_DEFAULT_* provides container defaults.
	pureEnvCfg, err := LoadLookup(nil, mapLookup(map[string]string{
		"HEARD_DEFAULT_LISTEN_ADDR": "0.0.0.0:4327",
		"HEARD_DEFAULT_DATA_DIR":    dataDir,
		"HEARD_AUTH_TOKEN":          "env-tok",
	}))
	if err != nil {
		t.Fatalf("LoadLookup without yaml failed: %v", err)
	}
	if pureEnvCfg.ListenAddr != "0.0.0.0:4327" || pureEnvCfg.DataDir != dataDir || pureEnvCfg.ConfigFile != "" {
		t.Fatalf("unexpected container default config: listen=%q data=%q cfg=%q",
			pureEnvCfg.ListenAddr, pureEnvCfg.DataDir, pureEnvCfg.ConfigFile)
	}

	// With <HEARD_DEFAULT_DATA_DIR>/config.yaml, YAML auto-loads AND overrides HEARD_DEFAULT_LISTEN_ADDR/DATA_DIR.
	customData := filepath.Join(dataDir, "nested")
	cfgPath := writeTestConfigFile(t, dataDir, "config.yaml", `
server:
  listen_addr: "0.0.0.0:9999"
  data_dir: "`+filepath.ToSlash(customData)+`"
  auth_token: "yaml-tok"
`, 0o600)

	yamlCfg, err := LoadLookup(nil, mapLookup(map[string]string{
		"HEARD_DEFAULT_LISTEN_ADDR": "0.0.0.0:4327",
		"HEARD_DEFAULT_DATA_DIR":    dataDir,
	}))
	if err != nil {
		t.Fatalf("LoadLookup with auto-discovered yaml failed: %v", err)
	}
	if yamlCfg.ConfigFile != filepath.Clean(cfgPath) {
		t.Errorf("ConfigFile = %q, want %q", yamlCfg.ConfigFile, filepath.Clean(cfgPath))
	}
	if yamlCfg.ListenAddr != "0.0.0.0:9999" {
		t.Errorf("ListenAddr = %q, want 0.0.0.0:9999 (YAML must override HEARD_DEFAULT_LISTEN_ADDR)", yamlCfg.ListenAddr)
	}
	if yamlCfg.DataDir != filepath.ToSlash(customData) {
		t.Errorf("DataDir = %q, want %q", yamlCfg.DataDir, filepath.ToSlash(customData))
	}
	if yamlCfg.InboxDir != filepath.Join(filepath.ToSlash(customData), "inbox") {
		t.Errorf("InboxDir = %q, want derived inbox under YAML data_dir", yamlCfg.InboxDir)
	}
}

func TestLoadBootstrapExplicitAndAutoProbeSemantics(t *testing.T) {
	emptyDir := t.TempDir()

	// 1. Auto-probe missing <data-dir>/config.yaml silently skips.
	cfg, err := LoadLookup([]string{"--data-dir", emptyDir}, mapLookup(map[string]string{
		"HEARD_AUTH_TOKEN": "tok",
	}))
	if err != nil {
		t.Fatalf("expected missing auto-probed config.yaml to skip cleanly, got: %v", err)
	}
	if cfg.ConfigFile != "" {
		t.Fatalf("ConfigFile = %q, want empty", cfg.ConfigFile)
	}

	// 2. Explicit --config missing -> hard error.
	missingPath := filepath.Join(emptyDir, "missing.yaml")
	if _, err := LoadLookup([]string{"--config", missingPath}, mapLookup(map[string]string{
		"HEARD_AUTH_TOKEN": "tok",
	})); err == nil {
		t.Fatal("expected error when explicit --config file does not exist")
	}

	// 3. Explicit --config "" -> hard error.
	if _, err := LoadLookup([]string{"--config", ""}, mapLookup(map[string]string{
		"HEARD_AUTH_TOKEN": "tok",
	})); err == nil {
		t.Fatal("expected error when explicit --config is empty")
	}

	// 4. Explicit HEARD_CONFIG missing -> hard error.
	if _, err := LoadLookup(nil, mapLookup(map[string]string{
		"HEARD_CONFIG":     missingPath,
		"HEARD_AUTH_TOKEN": "tok",
	})); err == nil {
		t.Fatal("expected error when explicit HEARD_CONFIG file does not exist")
	}

	// 5. Auto-probed <data-dir>/config.yaml present but malformed -> hard error.
	badDir := t.TempDir()
	writeTestConfigFile(t, badDir, "config.yaml", "server:\n  listen_addr: [invalid\n", 0o600)
	if _, err := LoadLookup([]string{"--data-dir", badDir}, mapLookup(map[string]string{
		"HEARD_AUTH_TOKEN": "tok",
	})); err == nil {
		t.Fatal("expected error when auto-probed config.yaml is malformed")
	}

	// 6. Empty/comments-only config.yaml is valid and falls back to defaults/env.
	commentDir := t.TempDir()
	commentPath := writeTestConfigFile(t, commentDir, "config.yaml", "# comment only\n", 0o600)
	commentCfg, err := LoadLookup([]string{"--data-dir", commentDir}, mapLookup(map[string]string{
		"HEARD_AUTH_TOKEN": "tok",
	}))
	if err != nil {
		t.Fatalf("expected comments-only config.yaml to succeed, got: %v", err)
	}
	if commentCfg.ConfigFile != filepath.Clean(commentPath) {
		t.Fatalf("ConfigFile = %q, want %q", commentCfg.ConfigFile, filepath.Clean(commentPath))
	}
}

func TestLoadStrictYAMLValidationAndSecretSanitization(t *testing.T) {
	dir := t.TempDir()

	for _, tc := range []struct {
		name      string
		yaml      string
		wantSub   string
		forbidSub string
	}{
		{
			name: "unknown top-level key does not leak secret value",
			yaml: `
server:
  auth_token: "TOP_SECRET_AUTH_111"
unknown_section: "TOP_SECRET_UNKNOWN_222"
`,
			wantSub:   "unknown configuration field",
			forbidSub: "TOP_SECRET",
		},
		{
			name: "misspelled nested key does not leak secret",
			yaml: `
server:
  auth_tokn: "SECRET_TYPO_333"
`,
			wantSub:   "unknown configuration field",
			forbidSub: "SECRET_TYPO_333",
		},
		{
			name: "missing space after colon in flow mapping does not leak secret",
			yaml: `server: {auth_token:FAKE_SECRET_123}`,
			wantSub:   "unknown configuration field",
			forbidSub: "FAKE_SECRET_123",
		},
		{
			name: "unknown yaml anchor alias does not leak secret",
			yaml: `
server:
  auth_token: *FAKE_SECRET_123
`,
			wantSub:   "unknown YAML anchor",
			forbidSub: "FAKE_SECRET_123",
		},
		{
			name: "type mismatch does not echo secret scalar",
			yaml: `
server:
  auth_token: "ok"
  max_upload_bytes: "sk-secret-api-key-444"
`,
			wantSub:   "invalid configuration value type",
			forbidSub: "sk-secret-api-key-444",
		},
		{
			name: "invalid duration does not echo secret scalar",
			yaml: `
server:
  auth_token: "ok"
inbox:
  poll_interval: "sk-secret-duration-555"
`,
			wantSub:   "invalid duration",
			forbidSub: "sk-secret-duration-555",
		},
		{
			name: "negative duration rejected",
			yaml: `
server:
  auth_token: "ok"
pipeline:
  poll_interval: "-5s"
`,
			wantSub: "must not be negative",
		},
		{
			name: "non-string numeric duration rejected",
			yaml: `
server:
  auth_token: "ok"
pipeline:
  lease_ttl: 300
`,
			wantSub: "duration must be a string",
		},
		{
			name: "empty duration string rejected",
			yaml: `
server:
  auth_token: "ok"
inbox:
  poll_interval: ""
`,
			wantSub: "duration must not be empty",
		},
		{
			name: "malformed syntax near secret does not leak secret",
			yaml: `
server:
  auth_token: "SUPER_SECRET_SYNTAX_666
`,
			forbidSub: "SUPER_SECRET_SYNTAX_666",
		},
		{
			name: "multiple yaml documents rejected",
			yaml: `
server:
  auth_token: "tok"
---
server:
  listen_addr: "127.0.0.1:9999"
`,
			wantSub: "multiple YAML documents",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTestConfigFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".yaml", tc.yaml, 0o600)
			_, err := LoadLookup([]string{"--config", p}, mapLookup(nil))
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if tc.wantSub != "" && !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(err.Error(), tc.forbidSub) {
				t.Errorf("error leaked secret %q: %v", tc.forbidSub, err)
			}
		})
	}
}

func TestLoadRejectsSymlinkDirectoryAndOversizedConfig(t *testing.T) {
	dir := t.TempDir()
	target := writeTestConfigFile(t, dir, "real.yaml", "server:\n  auth_token: tok\n", 0o600)

	// Directory rejected.
	if _, err := LoadLookup([]string{"--config", dir}, mapLookup(nil)); err == nil {
		t.Fatal("expected error when --config points to a directory")
	}

	// Symlink rejected.
	if runtime.GOOS != "windows" {
		link := filepath.Join(dir, "link.yaml")
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("os.Symlink: %v", err)
		}
		if _, err := LoadLookup([]string{"--config", link}, mapLookup(nil)); err == nil || !strings.Contains(err.Error(), "symlink") {
			t.Fatalf("expected symlink error, got %v", err)
		}
	}

	// Oversized file (> 1 MiB) rejected.
	bigContent := "server:\n  auth_token: tok\n# " + strings.Repeat("a", maxConfigFileBytes+128) + "\n"
	bigPath := writeTestConfigFile(t, dir, "big.yaml", bigContent, 0o600)
	if _, err := LoadLookup([]string{"--config", bigPath}, mapLookup(nil)); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("expected max size error, got %v", err)
	}
}

func TestLoadConfigExampleYAMLValidAndAllFieldsRoundTrip(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.yaml")
	cfg, err := LoadLookup([]string{"--config", examplePath}, mapLookup(nil))
	if err != nil {
		t.Fatalf("config.example.yaml failed to load under KnownFields(true): %v", err)
	}
	if cfg.ListenAddr != DefaultListenAddr ||
		cfg.DataDir != DefaultDataDir ||
		cfg.InboxDir != filepath.Join(DefaultDataDir, "inbox") ||
		cfg.InboxPollInterval != DefaultInboxPollInterval ||
		cfg.MaxUploadBytes != DefaultMaxUploadBytes ||
		cfg.ASRLanguage != DefaultASRLanguage ||
		cfg.CorrectionMaxWindowTokens != DefaultCorrectionMaxWindowTokens ||
		cfg.PipelineWorkers != DefaultPipelineWorkers ||
		cfg.PipelineLeaseTTL != DefaultPipelineLeaseTTL ||
		cfg.PipelinePollInterval != DefaultPipelinePollInterval ||
		cfg.FFmpegBin != DefaultFFmpegBin ||
		cfg.PlaudAPIBaseURL != DefaultPlaudAPIBaseURL ||
		cfg.PlaudPollInterval != DefaultPlaudPollInterval ||
		cfg.AnkerLarkBin != DefaultAnkerLarkBin ||
		cfg.AnkerLarkOwnerIDs != DefaultAnkerLarkOwnerIDs ||
		cfg.AnkerLarkFilterMode != DefaultAnkerLarkFilterMode ||
		cfg.AnkerLarkPollInterval != DefaultAnkerLarkPollInterval ||
		cfg.AnkerLarkCommandTimeout != DefaultAnkerLarkCommandTimeout {
		t.Fatalf("config.example.yaml defaults mismatch: %+v", cfg)
	}

	// Now verify all Config fields round-trip with non-default values from YAML.
	dir := t.TempDir()
	fullPath := writeTestConfigFile(t, dir, "full.yaml", `
server:
  listen_addr: "0.0.0.0:18080"
  data_dir: "/srv/heard/data"
  timezone: "Asia/Shanghai"
  auth_token: "full-auth-secret"
  max_upload_bytes: 104857600
local_infer:
  url: "http://100.64.0.10:8090"
  api_key: "li-secret"
inbox:
  dir: "/srv/heard/custom-inbox"
  poll_interval: "500ms"
asr:
  provider: "deepgram"
  base_url: "https://api.deepgram.example"
  api_key: "dg-secret"
  model: "nova-3"
  language: "en-US"
  response_format: "diarized_json"
  timeout: "8m"
embedding:
  base_url: "https://emb.example/v1"
  api_key: "emb-secret"
  model: "text-embedding-3-large"
llm:
  base_url: "https://llm.example/v1"
  api_key: "llm-secret"
  model: "gpt-4o"
correction:
  enabled: true
  base_url: "https://corr.example/v1"
  api_key: "corr-secret"
  model: "gpt-4o-mini"
  max_window_tokens: 48000
pipeline:
  workers: 2
  lease_ttl: "3m"
  poll_interval: "1500ms"
  ffmpeg_bin: "/opt/bin/ffmpeg"
onnx:
  bin: "/usr/local/bin/heard-onnx-helper"
  vad_model: "/models/silero_vad.onnx"
  speaker_model: "/models/cnceleb_resnet34_LM.onnx"
pullsync:
  plaud:
    enabled: true
    api_base: "https://platform.plaud.cn/developer/api"
    read_api_base: "https://mcp.plaud.cn"
    refresh_url: "https://mcp.plaud.cn/token"
    token_file: "/srv/heard/plaud.json"
    client_id: "plaud-cid"
    poll_interval: "4m"
  anker_lark:
    enabled: true
    bin: "/opt/bin/lark-cli"
    profile: "work"
    owner_ids: "ou_1,ou_2"
    filter_mode: "all"
    poll_interval: "6m"
    command_timeout: "20s"
`, 0o600)

	full, err := LoadLookup([]string{"--config", fullPath}, mapLookup(nil))
	if err != nil {
		t.Fatalf("full YAML round-trip failed: %v", err)
	}
	if full.ListenAddr != "0.0.0.0:18080" ||
		full.DataDir != "/srv/heard/data" ||
		full.Timezone != "Asia/Shanghai" ||
		full.AuthToken != "full-auth-secret" ||
		full.MaxUploadBytes != 104857600 ||
		full.LocalInferURL != "http://100.64.0.10:8090" ||
		full.LocalInferAPIKey != "li-secret" ||
		full.InboxDir != "/srv/heard/custom-inbox" ||
		full.InboxPollInterval != 500*time.Millisecond ||
		full.ASRProvider != "deepgram" ||
		full.ASRBaseURL != "https://api.deepgram.example" ||
		full.ASRAPIKey != "dg-secret" ||
		full.ASRModel != "nova-3" ||
		full.ASRLanguage != "en-US" ||
		full.ASRResponseFormat != "diarized_json" ||
		full.ASRTimeout != 8*time.Minute ||
		full.EmbeddingBaseURL != "https://emb.example/v1" ||
		full.EmbeddingAPIKey != "emb-secret" ||
		full.EmbeddingModel != "text-embedding-3-large" ||
		full.LLMBaseURL != "https://llm.example/v1" ||
		full.LLMAPIKey != "llm-secret" ||
		full.LLMModel != "gpt-4o" ||
		!full.CorrectionActive() ||
		full.CorrectionBaseURL != "https://corr.example/v1" ||
		full.CorrectionAPIKey != "corr-secret" ||
		full.CorrectionModel != "gpt-4o-mini" ||
		full.CorrectionMaxWindowTokens != 48000 ||
		full.PipelineWorkers != 2 ||
		full.PipelineLeaseTTL != 3*time.Minute ||
		full.PipelinePollInterval != 1500*time.Millisecond ||
		full.FFmpegBin != "/opt/bin/ffmpeg" ||
		full.ONNXBin != "/usr/local/bin/heard-onnx-helper" ||
		full.ONNXVADModel != "/models/silero_vad.onnx" ||
		full.ONNXSpeakerModel != "/models/cnceleb_resnet34_LM.onnx" ||
		!full.PlaudEnabled ||
		full.PlaudAPIBaseURL != "https://platform.plaud.cn/developer/api" ||
		full.PlaudReadAPIBaseURL != "https://mcp.plaud.cn" ||
		full.PlaudRefreshURL != "https://mcp.plaud.cn/token" ||
		full.PlaudTokenFile != "/srv/heard/plaud.json" ||
		full.PlaudClientID != "plaud-cid" ||
		full.PlaudPollInterval != 4*time.Minute ||
		!full.AnkerLarkEnabled ||
		full.AnkerLarkBin != "/opt/bin/lark-cli" ||
		full.AnkerLarkProfile != "work" ||
		full.AnkerLarkOwnerIDs != "ou_1,ou_2" ||
		full.AnkerLarkFilterMode != "all" ||
		full.AnkerLarkPollInterval != 6*time.Minute ||
		full.AnkerLarkCommandTimeout != 20*time.Second {
		t.Fatalf("full YAML round-trip mismatch: %+v", full)
	}
}

func TestConfigFileSecretPermissionsWarningDetection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits are not enforced on Windows")
	}

	dir := t.TempDir()

	// 0644 WITH secret in YAML -> insecure warning flag true.
	secretWide := writeTestConfigFile(t, dir, "secret-wide.yaml", "server:\n  auth_token: my-secret\n", 0o644)
	cfgWide, err := LoadLookup([]string{"--config", secretWide}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup secretWide: %v", err)
	}
	if !cfgWide.ConfigFilePermissionsInsecure || cfgWide.ConfigFilePerm != 0o644 {
		t.Fatalf("want insecure=true perm=0644, got insecure=%v perm=%04o",
			cfgWide.ConfigFilePermissionsInsecure, cfgWide.ConfigFilePerm)
	}

	// 0600 WITH secret in YAML -> secure.
	secretTight := writeTestConfigFile(t, dir, "secret-tight.yaml", "server:\n  auth_token: my-secret\n", 0o600)
	cfgTight, err := LoadLookup([]string{"--config", secretTight}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup secretTight: %v", err)
	}
	if cfgTight.ConfigFilePermissionsInsecure {
		t.Fatalf("want insecure=false for 0600, got true (perm=%04o)", cfgTight.ConfigFilePerm)
	}

	// 0644 WITHOUT secrets in YAML (auth_token supplied via env) -> no false alarm.
	noSecretWide := writeTestConfigFile(t, dir, "nosecret-wide.yaml", "server:\n  listen_addr: \"127.0.0.1:8081\"\n", 0o644)
	cfgNoSecret, err := LoadLookup([]string{"--config", noSecretWide}, mapLookup(map[string]string{
		"HEARD_AUTH_TOKEN": "env-secret",
	}))
	if err != nil {
		t.Fatalf("LoadLookup noSecretWide: %v", err)
	}
	if cfgNoSecret.ConfigFilePermissionsInsecure {
		t.Fatal("expected insecure=false when config.yaml contains no secrets")
	}
}

func TestStorageConfigYAMLEnvFlagsAndValidation(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTestConfigFile(t, dir, "storage.yaml", `
server:
  data_dir: "/tmp/heard-storage-test"
storage:
  prune_noise_after_days: 14
  prune_duplicates_after_days: 30
  backup_dir: "/srv/heard/backups"
  backup_interval_hours: 24
  backup_keep_count: 5
`, 0o600)

	cfg, err := LoadLookup([]string{"--config", cfgPath}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup storage.yaml: %v", err)
	}
	if cfg.StoragePruneNoiseAfterDays != 14 ||
		cfg.StoragePruneDuplicatesAfterDays != 30 ||
		cfg.StorageBackupDir != "/srv/heard/backups" ||
		cfg.BackupDir() != "/srv/heard/backups" ||
		cfg.StorageBackupIntervalHours != 24 ||
		cfg.StorageBackupKeepCount != 5 {
		t.Fatalf("storage YAML mismatch: %+v", cfg)
	}

	over, err := LoadLookup(
		[]string{"--config", cfgPath, "--storage-backup-keep-count=10"},
		mapLookup(map[string]string{
			"HEARD_STORAGE_PRUNE_NOISE_AFTER_DAYS": "7",
			"HEARD_STORAGE_BACKUP_KEEP_COUNT":      "3",
		}),
	)
	if err != nil {
		t.Fatalf("LoadLookup overrides: %v", err)
	}
	if over.StoragePruneNoiseAfterDays != 7 || over.StorageBackupKeepCount != 10 {
		t.Fatalf("storage precedence mismatch: noise=%d keep=%d", over.StoragePruneNoiseAfterDays, over.StorageBackupKeepCount)
	}

	if _, err := LoadLookup([]string{"--storage-prune-noise-after-days=-1"}, mapLookup(nil)); err == nil {
		t.Fatal("expected negative prune_noise_after_days to fail validation")
	}
	if _, err := LoadLookup([]string{"--storage-prune-noise-after-days=106752"}, mapLookup(nil)); err == nil {
		t.Fatal("expected overflowing prune_noise_after_days=106752 to fail validation")
	}
	if _, err := LoadLookup([]string{"--storage-prune-duplicates-after-days=106752"}, mapLookup(nil)); err == nil {
		t.Fatal("expected overflowing prune_duplicates_after_days=106752 to fail validation")
	}
	if _, err := LoadLookup([]string{"--storage-backup-keep-count=-1"}, mapLookup(nil)); err == nil {
		t.Fatal("expected negative backup_keep_count to fail validation")
	}
}

func TestLoadLLMAndCorrectionParamsYAMLPrecedenceAndSanitization(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTestConfigFile(t, dir, "llm-reasoning.yaml", `
server:
  auth_token: "tok-yaml"
llm:
  base_url: "https://api.openai.com/v1"
  api_key: "sk-llm-yaml"
  model: "gpt-6.1-terra"
  reasoning_effort: "medium"
  temperature: "omit"
  top_p: ""
  max_completion_tokens: 8192
  seed: 0
  timeout: "6m"
correction:
  enabled: true
  reasoning_effort: "low"
  temperature: 0
  max_completion_tokens: 4096
  seed: "omit"
  timeout: "4m"
`, 0o600)

	cfg, err := LoadLookup([]string{"--config", cfgPath}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup llm-reasoning.yaml: %v", err)
	}
	if cfg.EffectiveLLMReasoningEffort() != "medium" ||
		!cfg.EffectiveLLMTemperature().Set || !cfg.EffectiveLLMTemperature().Omit ||
		cfg.EffectiveLLMTopP().Set ||
		cfg.EffectiveLLMMaxCompletionTokens() != 8192 ||
		cfg.EffectiveLLMSeed().IntPtr() == nil || *cfg.EffectiveLLMSeed().IntPtr() != 0 ||
		cfg.EffectiveLLMTimeout() != 6*time.Minute {
		t.Fatalf("unexpected YAML llm params: %+v", cfg)
	}
	if cfg.EffectiveCorrectionReasoningEffort() != "low" ||
		cfg.EffectiveCorrectionTemperature().FloatPtr() == nil || *cfg.EffectiveCorrectionTemperature().FloatPtr() != 0 ||
		cfg.EffectiveCorrectionMaxCompletionTokens() != 4096 ||
		!cfg.EffectiveCorrectionSeed().Omit || cfg.EffectiveCorrectionSeed().IntPtr() != nil ||
		cfg.EffectiveCorrectionTimeout() != 4*time.Minute {
		t.Fatalf("unexpected YAML correction params: %+v", cfg)
	}

	// Precedence: CLI > Env > YAML, and unset CLI flags must not clobber YAML values.
	over, err := LoadLookup([]string{
		"--config", cfgPath,
		"--llm-reasoning-effort", "high",
		"--llm-temperature", "auto",
	}, mapLookup(map[string]string{
		"HEARD_LLM_REASONING_EFFORT":         "xhigh",
		"HEARD_LLM_CORRECT_REASONING_EFFORT": "none",
		"HEARD_LLM_TIMEOUT":                  "9m",
		"HEARD_LLM_TEMPERATURE":              "",
	}))
	if err != nil {
		t.Fatalf("LoadLookup precedence: %v", err)
	}
	if over.EffectiveLLMReasoningEffort() != "high" {
		t.Fatalf("CLI flag did not override env/YAML reasoning_effort: %q", over.EffectiveLLMReasoningEffort())
	}
	if over.EffectiveLLMTemperature().Set {
		t.Fatalf("CLI --llm-temperature=auto should reset YAML omit back to auto, got %+v", over.EffectiveLLMTemperature())
	}
	if over.EffectiveLLMTimeout() != 9*time.Minute {
		t.Fatalf("Env HEARD_LLM_TIMEOUT did not override YAML: %v", over.EffectiveLLMTimeout())
	}
	if over.EffectiveCorrectionReasoningEffort() != "none" || over.EffectiveCorrectionMaxCompletionTokens() != 4096 {
		t.Fatalf("Env/YAML merge on correction mismatch: effort=%q max_comp=%d",
			over.EffectiveCorrectionReasoningEffort(), over.EffectiveCorrectionMaxCompletionTokens())
	}

	// Secret sanitization on invalid optional float / optional int YAML scalars.
	for _, tc := range []struct {
		name      string
		yaml      string
		wantSub   string
		forbidSub string
	}{
		{
			name: "invalid temperature scalar does not leak secret",
			yaml: `
server:
  auth_token: "tok"
llm:
  temperature: "SECRET_TEMP_TOKEN_111"
`,
			wantSub:   "invalid numeric option",
			forbidSub: "SECRET_TEMP_TOKEN_111",
		},
		{
			name: "invalid seed scalar does not leak secret",
			yaml: `
server:
  auth_token: "tok"
correction:
  seed: "SECRET_SEED_TOKEN_222"
`,
			wantSub:   "invalid integer option",
			forbidSub: "SECRET_SEED_TOKEN_222",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTestConfigFile(t, dir, strings.ReplaceAll(tc.name, " ", "_")+".yaml", tc.yaml, 0o600)
			_, err := LoadLookup([]string{"--config", p}, mapLookup(nil))
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want %q", err.Error(), tc.wantSub)
			}
			if strings.Contains(err.Error(), tc.forbidSub) {
				t.Errorf("error leaked secret %q: %v", tc.forbidSub, err)
			}
		})
	}
}

func TestLoadCorrectionAudioGroundedYAMLAndPrecedence(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeTestConfigFile(t, dir, "audio_correct.yaml", `
server:
  auth_token: "tok"
llm:
  base_url: "https://api.example.com/v1"
  api_key: "sk-llm"
  model: "gemini-2.5-pro"
correction:
  audio_grounded: true
  audio_mode: "manual"
`, 0o600)

	cfg, err := LoadLookup([]string{"--config", cfgPath}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup YAML audio correction: %v", err)
	}
	if !cfg.CorrectionAudioGrounded {
		t.Fatal("expected CorrectionAudioGrounded=true from YAML")
	}
	if cfg.CorrectionAudioMode != "manual" {
		t.Fatalf("CorrectionAudioMode = %q, want manual", cfg.CorrectionAudioMode)
	}

	// Env overrides YAML.
	cfgEnv, err := LoadLookup([]string{"--config", cfgPath}, mapLookup(map[string]string{
		"HEARD_CORRECTION_AUDIO_MODE": "auto",
	}))
	if err != nil {
		t.Fatalf("LoadLookup env override: %v", err)
	}
	if !cfgEnv.CorrectionAudioGrounded || cfgEnv.CorrectionAudioMode != "auto" {
		t.Fatalf("unexpected env override result: grounded=%v mode=%q", cfgEnv.CorrectionAudioGrounded, cfgEnv.CorrectionAudioMode)
	}

	// Invalid YAML audio_mode fails validation.
	badPath := writeTestConfigFile(t, dir, "bad_audio_mode.yaml", `
server:
  auth_token: "tok"
correction:
  audio_grounded: true
  audio_mode: "bogus"
`, 0o600)
	if _, err := LoadLookup([]string{"--config", badPath}, mapLookup(nil)); err == nil {
		t.Fatal("expected validation error for invalid YAML correction.audio_mode")
	}
}

func TestYAMLSeedASRConfigAndSecretPermissionWarning(t *testing.T) {
	dir := t.TempDir()
	yamlText := `
server:
  data_dir: "` + dir + `"
asr:
  provider: "seed_asr"
  seed_api_key: "yaml-seed-key"
  seed_resource_id: "volc.seedasr.auc"
  seed_base_url: "https://openspeech.bytedance.com/api/v3/auc/bigmodel"
  seed_timeout: "15m"
`
	p := writeTestConfigFile(t, dir, "seed.yaml", yamlText, 0o644)
	cfg, err := LoadLookup([]string{"--config", p}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup seed.yaml: %v", err)
	}
	if cfg.EffectiveASRProvider() != "seed_asr" ||
		cfg.EffectiveSeedASRAPIKey() != "yaml-seed-key" ||
		cfg.EffectiveSeedASRResourceID() != "volc.seedasr.auc" ||
		cfg.EffectiveSeedASRTimeout() != 15*time.Minute {
		t.Fatalf("unexpected YAML seed_asr config: %+v", cfg)
	}
	if runtime.GOOS != "windows" && !cfg.ConfigFilePermissionsInsecure {
		t.Fatalf("expected ConfigFilePermissionsInsecure=true for 0644 file with asr.seed_api_key")
	}
}
