package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVoiceprintConfigDefaultsAndYAML(t *testing.T) {
	cfg, err := Load(nil, func(k string) string {
		if k == "HEARD_AUTH_TOKEN" {
			return "secret-token"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfg.VoiceprintMode != "auto" || cfg.VoiceprintHighThreshold != 0.72 || cfg.VoiceprintLowThreshold != 0.55 || cfg.VoiceprintMargin != 0.08 || !cfg.VoiceprintAutoBindSelf || cfg.VoiceprintMaxSamplesPerSpeaker != 20 || cfg.VoiceprintTimeout != 2*time.Minute {
		t.Fatalf("unexpected voiceprint defaults: %+v", cfg)
	}

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yamlContent := `
server:
  auth_token: "yaml-secret"
onnx:
  bin: "/usr/local/bin/heard-onnx-helper"
  vad_model: "/models/silero_vad.onnx"
  speaker_model: "/models/cnceleb_resnet34_LM.onnx"
voiceprint:
  mode: "cli"
  model_id: "wespeaker-cnceleb-resnet34-lm-v1"
  high_threshold: 0.76
  low_threshold: 0.58
  margin: 0.10
  auto_bind_self: false
  max_samples_per_speaker: 15
  timeout: "90s"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	cfg, err = Load([]string{"--config", yamlPath}, nil)
	if err != nil {
		t.Fatalf("Load yaml: %v", err)
	}
	if cfg.VoiceprintMode != "cli" || cfg.ONNXBin != "/usr/local/bin/heard-onnx-helper" || cfg.VoiceprintModelID != "wespeaker-cnceleb-resnet34-lm-v1" || cfg.ONNXSpeakerModel != "/models/cnceleb_resnet34_LM.onnx" || cfg.ONNXVADModel != "/models/silero_vad.onnx" || cfg.VoiceprintHighThreshold != 0.76 || cfg.VoiceprintLowThreshold != 0.58 || cfg.VoiceprintMargin != 0.10 || cfg.VoiceprintAutoBindSelf || cfg.VoiceprintMaxSamplesPerSpeaker != 15 || cfg.VoiceprintTimeout != 90*time.Second {
		t.Fatalf("unexpected yaml voiceprint config: %+v", cfg)
	}
}

func TestVoiceprintAutoDetectionAndONNXConsolidation(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "heard-onnx-helper")
	modelsDir := filepath.Join(dir, "models")
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		t.Fatalf("mkdir models: %v", err)
	}
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write fake bin: %v", err)
	}
	vadPath := filepath.Join(modelsDir, "silero_vad.onnx")
	spkPath := filepath.Join(modelsDir, "cnceleb_resnet34_LM.onnx")
	if err := os.WriteFile(vadPath, []byte("vad"), 0o600); err != nil {
		t.Fatalf("write vad: %v", err)
	}
	if err := os.WriteFile(spkPath, []byte("spk"), 0o600); err != nil {
		t.Fatalf("write spk: %v", err)
	}

	cfg := defaultConfig()
	resolved := resolveONNXWithProbes(cfg, []string{fakeBin}, []string{modelsDir}, func(string) (string, error) {
		return "", errors.New("not in PATH")
	})
	if resolved.Bin != fakeBin || resolved.VADModel != vadPath || resolved.SpeakerModel != spkPath {
		t.Fatalf("unexpected auto-probed ONNX paths: %+v", resolved)
	}
	if mode := cfg.EffectiveVoiceprintMode(resolved); mode != "cli" {
		t.Fatalf("EffectiveVoiceprintMode(local ONNX) = %q, want cli", mode)
	}
	if mode := cfg.EffectiveVoiceprintMode(ResolvedONNX{Bin: fakeBin, SpeakerModel: spkPath}); mode != "disabled" {
		t.Fatalf("EffectiveVoiceprintMode(missing VAD model) = %q, want disabled", mode)
	}
	if mode := cfg.EffectiveVoiceprintMode(ResolvedONNX{Bin: fakeBin, VADModel: vadPath}); mode != "disabled" {
		t.Fatalf("EffectiveVoiceprintMode(missing speaker model) = %q, want disabled", mode)
	}
	if mode := cfg.EffectiveVoiceprintMode(ResolvedONNX{}); mode != "disabled" {
		t.Fatalf("EffectiveVoiceprintMode(neither) = %q, want disabled", mode)
	}
	if gotID := DeriveVoiceprintModelID("", "", spkPath); gotID != DefaultVoiceprintModelID {
		t.Fatalf("DeriveVoiceprintModelID(default WeSpeaker) = %q, want %q", gotID, DefaultVoiceprintModelID)
	}
	for _, legacyExplicit := range []string{"cnceleb_resnet34_LM", "wespeaker-cnceleb-resnet34-lm"} {
		if gotID := DeriveVoiceprintModelID(legacyExplicit, "", spkPath); gotID != DefaultVoiceprintModelID {
			t.Fatalf("DeriveVoiceprintModelID(legacy explicit %q) = %q, want %q", legacyExplicit, gotID, DefaultVoiceprintModelID)
		}
	}
	if gotID := DeriveVoiceprintModelID("my-custom-vp-v1", "", spkPath); gotID != "my-custom-vp-v1" {
		t.Fatalf("DeriveVoiceprintModelID(custom explicit) = %q, want my-custom-vp-v1", gotID)
	}
	if gotID := DeriveVoiceprintModelID("", "", filepath.Join(modelsDir, "custom_speaker.onnx")); gotID != "custom_speaker" {
		t.Fatalf("DeriveVoiceprintModelID(custom) = %q, want custom_speaker", gotID)
	}
	if resolved.Threads != DefaultONNXThreads {
		t.Fatalf("resolved.Threads = %d, want %d", resolved.Threads, DefaultONNXThreads)
	}
}

func TestONNXThreadsConfigPrecedenceAndValidation(t *testing.T) {
	cfgDef, err := Load(nil, func(k string) string {
		if k == "HEARD_AUTH_TOKEN" {
			return "tok"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load default: %v", err)
	}
	if cfgDef.ONNXThreads != 1 || cfgDef.ResolveONNX().Threads != 1 {
		t.Fatalf("default ONNXThreads = %d (resolved=%d), want 1", cfgDef.ONNXThreads, cfgDef.ResolveONNX().Threads)
	}

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(yamlPath, []byte("server:\n  auth_token: \"tok\"\nonnx:\n  threads: 2\n"), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	cfgYAML, err := Load([]string{"--config", yamlPath}, nil)
	if err != nil {
		t.Fatalf("Load yaml: %v", err)
	}
	if cfgYAML.ONNXThreads != 2 || cfgYAML.ResolveONNX().Threads != 2 {
		t.Fatalf("yaml ONNXThreads = %d, want 2", cfgYAML.ONNXThreads)
	}

	cfgEnv, err := Load([]string{"--config", yamlPath}, func(k string) string {
		if k == "HEARD_ONNX_THREADS" {
			return "3"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load env: %v", err)
	}
	if cfgEnv.ONNXThreads != 3 || cfgEnv.ResolveONNX().Threads != 3 {
		t.Fatalf("env ONNXThreads = %d, want 3", cfgEnv.ONNXThreads)
	}

	cfgFlag, err := Load([]string{"--config", yamlPath, "--onnx-threads", "4"}, func(k string) string {
		if k == "HEARD_ONNX_THREADS" {
			return "3"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load flag: %v", err)
	}
	if cfgFlag.ONNXThreads != 4 {
		t.Fatalf("flag ONNXThreads = %d, want 4", cfgFlag.ONNXThreads)
	}

	if _, err := Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_ONNX_THREADS":
			return "0"
		default:
			return ""
		}
	}); err == nil || !strings.Contains(err.Error(), "HEARD_ONNX_THREADS") {
		t.Fatalf("expected validation error for HEARD_ONNX_THREADS=0, got %v", err)
	}
}

func TestVoiceprintConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name: "cli missing bin and model",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":      "tok",
				"HEARD_VOICEPRINT_MODE": "cli",
			},
			wantErr: "HEARD_ONNX_BIN",
		},
		{
			name: "cli missing vad model",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":         "tok",
				"HEARD_VOICEPRINT_MODE":    "cli",
				"HEARD_ONNX_BIN":           "/usr/local/bin/heard-onnx-helper",
				"HEARD_ONNX_SPEAKER_MODEL": "/models/cnceleb_resnet34_LM.onnx",
			},
			wantErr: "HEARD_ONNX_VAD_MODEL",
		},
		{
			name: "http invalid endpoint",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":          "tok",
				"HEARD_VOICEPRINT_MODE":     "http",
				"HEARD_VOICEPRINT_ENDPOINT": "not-a-url",
			},
			wantErr: "HEARD_VOICEPRINT_ENDPOINT",
		},
		{
			name: "unsupported mode",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":      "tok",
				"HEARD_VOICEPRINT_MODE": "grpc",
			},
			wantErr: "HEARD_VOICEPRINT_MODE",
		},
		{
			name: "low >= high threshold",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":                "tok",
				"HEARD_VOICEPRINT_HIGH_THRESHOLD": "0.60",
				"HEARD_VOICEPRINT_LOW_THRESHOLD":  "0.65",
			},
			wantErr: "HEARD_VOICEPRINT_LOW_THRESHOLD",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(nil, func(k string) string { return tc.env[k] })
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}

	// HTTP mode does not require hand-filling model_id.
	cfg, err := Load(nil, func(k string) string {
		m := map[string]string{
			"HEARD_AUTH_TOKEN":          "tok",
			"HEARD_VOICEPRINT_MODE":     "http",
			"HEARD_VOICEPRINT_ENDPOINT": "http://127.0.0.1:8091",
		}
		return m[k]
	})
	if err != nil {
		t.Fatalf("valid HTTP voiceprint config failed: %v", err)
	}
	if cfg.VoiceprintMode != "http" || cfg.VoiceprintEndpoint != "http://127.0.0.1:8091" {
		t.Fatalf("unexpected HTTP config: %+v", cfg)
	}
}
