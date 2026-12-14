package config

import (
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
	if cfg.VoiceprintEnabled {
		t.Fatal("expected voiceprint disabled by default")
	}
	if cfg.VoiceprintMode != "disabled" || cfg.VoiceprintHighThreshold != 0.72 || cfg.VoiceprintLowThreshold != 0.55 || cfg.VoiceprintMargin != 0.08 || !cfg.VoiceprintAutoBindSelf || cfg.VoiceprintMaxSamplesPerSpeaker != 20 || cfg.VoiceprintTimeout != 2*time.Minute {
		t.Fatalf("unexpected voiceprint defaults: %+v", cfg)
	}

	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "config.yaml")
	yamlContent := `
server:
  auth_token: "yaml-secret"
voiceprint:
  enabled: true
  mode: "cli"
  bin: "/usr/local/bin/heard-onnx-helper"
  model_id: "3dspeaker-campplus-zh-en-onnx-v1"
  model_path: "/models/campplus.onnx"
  vad_model_path: "/models/silero_vad.onnx"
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
	if !cfg.VoiceprintEnabled || cfg.VoiceprintMode != "cli" || cfg.VoiceprintBin != "/usr/local/bin/heard-onnx-helper" || cfg.VoiceprintModelID != "3dspeaker-campplus-zh-en-onnx-v1" || cfg.VoiceprintModelPath != "/models/campplus.onnx" || cfg.VoiceprintVADModelPath != "/models/silero_vad.onnx" || cfg.VoiceprintHighThreshold != 0.76 || cfg.VoiceprintLowThreshold != 0.58 || cfg.VoiceprintMargin != 0.10 || cfg.VoiceprintAutoBindSelf || cfg.VoiceprintMaxSamplesPerSpeaker != 15 || cfg.VoiceprintTimeout != 90*time.Second {
		t.Fatalf("unexpected yaml voiceprint config: %+v", cfg)
	}
}

func TestVoiceprintConfigValidation(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name: "enabled cli missing bin and model",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":         "tok",
				"HEARD_VOICEPRINT_ENABLED": "true",
				"HEARD_VOICEPRINT_MODE":    "cli",
			},
			wantErr: "HEARD_VOICEPRINT_MODEL_ID",
		},
		{
			name: "enabled http invalid endpoint",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":          "tok",
				"HEARD_VOICEPRINT_ENABLED":  "true",
				"HEARD_VOICEPRINT_MODE":     "http",
				"HEARD_VOICEPRINT_MODEL_ID": "m1",
				"HEARD_VOICEPRINT_ENDPOINT": "not-a-url",
			},
			wantErr: "HEARD_VOICEPRINT_ENDPOINT",
		},
		{
			name: "enabled disabled mode",
			env: map[string]string{
				"HEARD_AUTH_TOKEN":          "tok",
				"HEARD_VOICEPRINT_ENABLED":  "true",
				"HEARD_VOICEPRINT_MODE":     "disabled",
				"HEARD_VOICEPRINT_MODEL_ID": "m1",
			},
			wantErr: "HEARD_VOICEPRINT_MODE must be cli or http",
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

	cfg, err := Load(nil, func(k string) string {
		m := map[string]string{
			"HEARD_AUTH_TOKEN":          "tok",
			"HEARD_VOICEPRINT_ENABLED":  "true",
			"HEARD_VOICEPRINT_MODE":     "http",
			"HEARD_VOICEPRINT_ENDPOINT": "http://127.0.0.1:8091",
			"HEARD_VOICEPRINT_MODEL_ID": "campplus-v1",
		}
		return m[k]
	})
	if err != nil {
		t.Fatalf("valid HTTP voiceprint config failed: %v", err)
	}
	if !cfg.VoiceprintEnabled || cfg.VoiceprintMode != "http" || cfg.VoiceprintEndpoint != "http://127.0.0.1:8091" {
		t.Fatalf("unexpected HTTP config: %+v", cfg)
	}
}
