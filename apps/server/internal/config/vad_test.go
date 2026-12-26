package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVADAndShortEpisodeDefaultsPrecedenceAndValidation(t *testing.T) {
	baseEnv := map[string]string{"HEARD_AUTH_TOKEN": "tok"}
	cfg, err := LoadLookup(nil, mapLookup(baseEnv))
	if err != nil {
		t.Fatalf("LoadLookup defaults: %v", err)
	}
	if cfg.VADMode != "auto" ||
		cfg.VADMinDuration != 20*time.Minute ||
		cfg.ONNXBin != "" ||
		cfg.ONNXVADModel != "" ||
		cfg.VADSileroThreshold != 0.5 ||
		cfg.VADMinGap != 3*time.Minute ||
		cfg.VADMaxEpisodeDuration != 45*time.Minute ||
		cfg.VADMinSpeechDuration != 2*time.Second ||
		cfg.VADPadding != 500*time.Millisecond ||
		cfg.VADFFmpegNoiseDB != -35 ||
		cfg.ShortEpisodeMaxDuration != 60*time.Second ||
		!cfg.VADEnabled() {
		t.Fatalf("unexpected VAD defaults: %+v", cfg)
	}

	dir := t.TempDir()
	yamlPath := writeTestConfigFile(t, dir, "config.yaml", `
server:
  auth_token: "yaml-tok"
pipeline:
  short_episode_max_duration: "45s"
onnx:
  bin: "/usr/local/bin/heard-onnx-helper"
  vad_model: "/models/silero_vad.onnx"
vad:
  mode: "ffmpeg"
  min_duration: "30m"
  silero_threshold: 0.65
  min_gap: "4m"
  max_episode_duration: "50m"
  min_speech_duration: "3s"
  padding: "400ms"
  ffmpeg_noise_db: -40
`, 0o600)

	env := map[string]string{
		"HEARD_CONFIG":                     yamlPath,
		"HEARD_VAD_MIN_GAP":                "5m",
		"HEARD_VAD_FFMPEG_NOISE_DB":        "-32.5",
		"HEARD_SHORT_EPISODE_MAX_DURATION": "0s",
	}
	cfg2, err := LoadLookup([]string{
		"--vad-mode", "silero",
		"--vad-silero-threshold", "0.7",
	}, mapLookup(env))
	if err != nil {
		t.Fatalf("LoadLookup layered: %v", err)
	}
	if cfg2.ConfigFile != filepath.Clean(yamlPath) {
		t.Fatalf("ConfigFile = %q", cfg2.ConfigFile)
	}
	if cfg2.VADMode != "silero" || cfg2.VADSileroThreshold != 0.7 {
		t.Fatalf("flag overrides failed: %+v", cfg2)
	}
	if cfg2.VADMinGap != 5*time.Minute || cfg2.VADFFmpegNoiseDB != -32.5 || cfg2.ShortEpisodeMaxDuration != 0 {
		t.Fatalf("env overrides failed: %+v", cfg2)
	}
	if cfg2.VADMinDuration != 30*time.Minute ||
		cfg2.ONNXBin != "/usr/local/bin/heard-onnx-helper" ||
		cfg2.ONNXVADModel != "/models/silero_vad.onnx" ||
		cfg2.VADMaxEpisodeDuration != 50*time.Minute ||
		cfg2.VADMinSpeechDuration != 3*time.Second ||
		cfg2.VADPadding != 400*time.Millisecond {
		t.Fatalf("yaml values lost: %+v", cfg2)
	}

	disabledCfg, err := LoadLookup([]string{"--vad-mode", "disabled"}, mapLookup(baseEnv))
	if err != nil {
		t.Fatalf("disabled mode should be valid: %v", err)
	}
	if disabledCfg.VADEnabled() {
		t.Fatal("VADEnabled() = true for mode=disabled")
	}

	invalidCases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"bad_mode", map[string]string{"HEARD_VAD_MODE": "webrtc"}, "HEARD_VAD_MODE"},
		{"silero_missing_bin", map[string]string{"HEARD_VAD_MODE": "silero"}, "HEARD_ONNX_BIN"},
		{"threshold_zero", map[string]string{"HEARD_VAD_SILERO_THRESHOLD": "0"}, "HEARD_VAD_SILERO_THRESHOLD"},
		{"threshold_one", map[string]string{"HEARD_VAD_SILERO_THRESHOLD": "1"}, "HEARD_VAD_SILERO_THRESHOLD"},
		{"min_duration_zero", map[string]string{"HEARD_VAD_MIN_DURATION": "0s"}, "HEARD_VAD_MIN_DURATION"},
		{"min_gap_zero", map[string]string{"HEARD_VAD_MIN_GAP": "0s"}, "HEARD_VAD_MIN_GAP"},
		{"max_ep_zero", map[string]string{"HEARD_VAD_MAX_EPISODE_DURATION": "0s"}, "HEARD_VAD_MAX_EPISODE_DURATION"},
		{"min_speech_negative", map[string]string{"HEARD_VAD_MIN_SPEECH_DURATION": "-1s"}, "HEARD_VAD_MIN_SPEECH_DURATION"},
		{"padding_negative", map[string]string{"HEARD_VAD_PADDING": "-1ms"}, "HEARD_VAD_PADDING"},
		{"noise_db_too_low", map[string]string{"HEARD_VAD_FFMPEG_NOISE_DB": "-91"}, "HEARD_VAD_FFMPEG_NOISE_DB"},
		{"noise_db_too_high", map[string]string{"HEARD_VAD_FFMPEG_NOISE_DB": "-4"}, "HEARD_VAD_FFMPEG_NOISE_DB"},
		{"short_ep_negative", map[string]string{"HEARD_SHORT_EPISODE_MAX_DURATION": "-5s"}, "HEARD_SHORT_EPISODE_MAX_DURATION"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			merged := map[string]string{"HEARD_AUTH_TOKEN": "tok"}
			for k, v := range tc.env {
				merged[k] = v
			}
			_, err := LoadLookup(nil, mapLookup(merged))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestVADNearfieldFilterSourcesParsingPrecedenceAndMatching(t *testing.T) {
	baseEnv := map[string]string{"HEARD_AUTH_TOKEN": "tok"}

	// 1. Default: empty slice, zero breaking change.
	defCfg, err := LoadLookup(nil, mapLookup(baseEnv))
	if err != nil {
		t.Fatalf("LoadLookup defaults: %v", err)
	}
	if len(defCfg.VADNearfieldFilterSources) != 0 {
		t.Fatalf("default VADNearfieldFilterSources = %v, want empty", defCfg.VADNearfieldFilterSources)
	}
	if defCfg.ShouldNearfieldFilter("offline_bean") || defCfg.ShouldNearfieldFilter("") {
		t.Fatal("default ShouldNearfieldFilter must be false")
	}

	// 2. YAML parsing, normalization, and case-insensitive / trimmed matching.
	dir := t.TempDir()
	yamlPath := writeTestConfigFile(t, dir, "config.yaml", `
server:
  auth_token: "yaml-tok"
vad:
  nearfield_filter_sources:
    - " Offline_Bean "
    - "PHONE_MEMO"
    - "offline_bean"
    - "   "
`, 0o600)

	yamlCfg, err := LoadLookup([]string{"--config", yamlPath}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup yaml: %v", err)
	}
	if len(yamlCfg.VADNearfieldFilterSources) != 2 ||
		yamlCfg.VADNearfieldFilterSources[0] != "offline_bean" ||
		yamlCfg.VADNearfieldFilterSources[1] != "phone_memo" {
		t.Fatalf("VADNearfieldFilterSources = %v, want [offline_bean phone_memo]", yamlCfg.VADNearfieldFilterSources)
	}
	if !yamlCfg.ShouldNearfieldFilter("offline_bean") ||
		!yamlCfg.ShouldNearfieldFilter("  OFFLINE_BEAN ") ||
		!yamlCfg.ShouldNearfieldFilter("Phone_Memo") {
		t.Fatal("expected ShouldNearfieldFilter true for configured sources")
	}
	if yamlCfg.ShouldNearfieldFilter("desktop_macos") ||
		yamlCfg.ShouldNearfieldFilter("desktop_windows") ||
		yamlCfg.ShouldNearfieldFilter("   ") {
		t.Fatal("expected ShouldNearfieldFilter false for unconfigured/empty sources")
	}

	// 3. Env comma-separated list overrides YAML; empty env does not clobber YAML.
	emptyEnvCfg, err := LoadLookup([]string{"--config", yamlPath}, mapLookup(map[string]string{
		"HEARD_VAD_NEARFIELD_FILTER_SOURCES": "   ",
	}))
	if err != nil {
		t.Fatalf("LoadLookup empty env: %v", err)
	}
	if len(emptyEnvCfg.VADNearfieldFilterSources) != 2 {
		t.Fatalf("empty env clobbered YAML: %v", emptyEnvCfg.VADNearfieldFilterSources)
	}

	envCfg, err := LoadLookup([]string{"--config", yamlPath}, mapLookup(map[string]string{
		"HEARD_VAD_NEARFIELD_FILTER_SOURCES": " offline_bean , , MANUAL_IMPORT ",
	}))
	if err != nil {
		t.Fatalf("LoadLookup env: %v", err)
	}
	if len(envCfg.VADNearfieldFilterSources) != 2 ||
		envCfg.VADNearfieldFilterSources[0] != "offline_bean" ||
		envCfg.VADNearfieldFilterSources[1] != "manual_import" {
		t.Fatalf("env VADNearfieldFilterSources = %v, want [offline_bean manual_import]", envCfg.VADNearfieldFilterSources)
	}
	if envCfg.ShouldNearfieldFilter("phone_memo") || !envCfg.ShouldNearfieldFilter("manual_import") {
		t.Fatalf("env override matching mismatch: %v", envCfg.VADNearfieldFilterSources)
	}

	// 4. CLI flag overrides Env (and explicit empty CLI flag clears list).
	cliCfg, err := LoadLookup([]string{
		"--config", yamlPath,
		"--vad-nearfield-filter-sources", "OFFLINE_BEAN",
	}, mapLookup(map[string]string{
		"HEARD_VAD_NEARFIELD_FILTER_SOURCES": "manual_import",
	}))
	if err != nil {
		t.Fatalf("LoadLookup cli: %v", err)
	}
	if len(cliCfg.VADNearfieldFilterSources) != 1 || cliCfg.VADNearfieldFilterSources[0] != "offline_bean" {
		t.Fatalf("cli VADNearfieldFilterSources = %v, want [offline_bean]", cliCfg.VADNearfieldFilterSources)
	}

	clearedCfg, err := LoadLookup([]string{
		"--config", yamlPath,
		"--vad-nearfield-filter-sources=",
	}, mapLookup(nil))
	if err != nil {
		t.Fatalf("LoadLookup cli clear: %v", err)
	}
	if len(clearedCfg.VADNearfieldFilterSources) != 0 || clearedCfg.ShouldNearfieldFilter("offline_bean") {
		t.Fatalf("explicit empty CLI flag should clear sources, got %v", clearedCfg.VADNearfieldFilterSources)
	}
}
