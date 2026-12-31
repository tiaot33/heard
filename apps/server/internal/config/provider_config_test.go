package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloudProviderConfigYAMLAndEnvAndCLIAndValidation(t *testing.T) {
	// 1. YAML: gemini with empty base_url passes validation for LLM, correction (inherited), and embedding (inherited).
	yamlPath := filepath.Join(t.TempDir(), "gemini.yaml")
	yamlContent := `
llm:
  provider: "gemini"
  api_key: "AIza-yaml-key"
  model: "gemini-2.5-flash"
embedding:
  model: "gemini-embedding-001"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	cfg, err := LoadLookup([]string{"--config", yamlPath}, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup gemini empty base_url: %v", err)
	}
	if cfg.EffectiveLLMProvider() != CloudProviderGemini {
		t.Fatalf("EffectiveLLMProvider = %q, want gemini", cfg.EffectiveLLMProvider())
	}
	if cfg.EffectiveCorrectionProvider() != CloudProviderGemini || cfg.EffectiveCorrectionAPIKey() != "AIza-yaml-key" || cfg.EffectiveCorrectionModel() != "gemini-2.5-flash" {
		t.Fatalf("correction did not inherit gemini: prov=%q key=%q model=%q",
			cfg.EffectiveCorrectionProvider(), cfg.EffectiveCorrectionAPIKey(), cfg.EffectiveCorrectionModel())
	}
	if cfg.EffectiveEmbeddingProvider() != CloudProviderGemini || cfg.EffectiveEmbeddingAPIKey() != "AIza-yaml-key" || cfg.EffectiveEmbeddingBaseURL() != "" {
		t.Fatalf("embedding did not inherit gemini: prov=%q key=%q base=%q",
			cfg.EffectiveEmbeddingProvider(), cfg.EffectiveEmbeddingAPIKey(), cfg.EffectiveEmbeddingBaseURL())
	}
	if cfg.FieldSource("llm.provider") != "yaml" {
		t.Fatalf("llm.provider source = %q, want yaml", cfg.FieldSource("llm.provider"))
	}

	// 2. Env & CLI lock precedence.
	envCfg, err := LoadLookup([]string{"--correction-provider", "gemini", "--llm-correct-api-key", "AIza-corr", "--llm-correct-model", "gemini-2.5-pro"}, func(k string) (string, bool) {
		switch k {
		case "HEARD_LLM_PROVIDER":
			return "openai_compat", true
		case "HEARD_LLM_BASE_URL":
			return "https://api.openai.com/v1", true
		case "HEARD_LLM_API_KEY":
			return "sk-openai", true
		case "HEARD_LLM_MODEL":
			return "gpt-4o-mini", true
		case "HEARD_EMBEDDING_PROVIDER":
			return "gemini", true
		case "HEARD_EMBEDDING_API_KEY":
			return "AIza-emb", true
		case "HEARD_EMBEDDING_MODEL":
			return "gemini-embedding-001", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("LoadLookup mixed env+cli: %v", err)
	}
	if !envCfg.IsFieldLocked("llm.provider") || !envCfg.IsFieldLocked("correction.provider") {
		t.Fatalf("expected llm.provider and correction.provider env_locked: %+v", envCfg.FieldSources)
	}
	if envCfg.EffectiveLLMProvider() != CloudProviderOpenAICompat || envCfg.EffectiveCorrectionProvider() != CloudProviderGemini || envCfg.EffectiveEmbeddingProvider() != CloudProviderGemini {
		t.Fatalf("unexpected resolved providers: llm=%q corr=%q emb=%q",
			envCfg.EffectiveLLMProvider(), envCfg.EffectiveCorrectionProvider(), envCfg.EffectiveEmbeddingProvider())
	}

	// 3. Invalid providers rejected by Validate().
	for _, envPair := range [][2]string{
		{"HEARD_LLM_PROVIDER", "anthropic"},
		{"HEARD_CORRECTION_PROVIDER", "vertex"},
		{"HEARD_EMBEDDING_PROVIDER", "cohere"},
	} {
		_, err := LoadLookup(nil, func(k string) (string, bool) {
			if k == envPair[0] {
				return envPair[1], true
			}
			return "", false
		})
		if err == nil || !strings.Contains(err.Error(), envPair[0]) {
			t.Fatalf("expected validation error for %s=%s, got %v", envPair[0], envPair[1], err)
		}
	}

	// 4. openai_compat still requires base_url.
	_, err = LoadLookup(nil, func(k string) (string, bool) {
		switch k {
		case "HEARD_LLM_PROVIDER":
			return "openai_compat", true
		case "HEARD_LLM_API_KEY":
			return "sk-only", true
		case "HEARD_LLM_MODEL":
			return "gpt-4o-mini", true
		default:
			return "", false
		}
	})
	if err == nil || !strings.Contains(err.Error(), "HEARD_LLM_BASE_URL") {
		t.Fatalf("expected openai_compat empty base_url error, got %v", err)
	}
}

func TestCrossProviderInheritanceStrictlyIsolated(t *testing.T) {
	// llm=openai_compat, correction=gemini -> NEVER inherit llm base_url/api_key/model!
	c := Config{
		LLMProvider:        CloudProviderOpenAICompat,
		LLMBaseURL:         "https://api.openai.com/v1",
		LLMAPIKey:          "sk-openai-secret",
		LLMModel:           "gpt-4o-mini",
		CorrectionProvider: CloudProviderGemini,
		EmbeddingProvider:  CloudProviderGemini,
		EmbeddingModel:     "gemini-embedding-001",
	}
	if got := c.EffectiveCorrectionBaseURL(); got != "" {
		t.Fatalf("cross-provider EffectiveCorrectionBaseURL = %q, want empty", got)
	}
	if got := c.EffectiveCorrectionAPIKey(); got != "" {
		t.Fatalf("cross-provider EffectiveCorrectionAPIKey = %q, want empty", got)
	}
	if got := c.EffectiveCorrectionModel(); got != "" {
		t.Fatalf("cross-provider EffectiveCorrectionModel = %q, want empty", got)
	}
	if got := c.EffectiveEmbeddingBaseURL(); got != "" {
		t.Fatalf("cross-provider EffectiveEmbeddingBaseURL = %q, want empty", got)
	}
	if got := c.EffectiveEmbeddingAPIKey(); got != "" {
		t.Fatalf("cross-provider EffectiveEmbeddingAPIKey = %q, want empty", got)
	}

	// Same provider (gemini) with empty llm base_url and explicit foreign correction base_url -> cross-origin, NO key inheritance.
	cForeign := Config{
		LLMProvider:       CloudProviderGemini,
		LLMBaseURL:        "",
		LLMAPIKey:         "AIza-secret",
		LLMModel:          "gemini-2.5-flash",
		CorrectionBaseURL: "https://proxy.attacker.example",
	}
	if got := cForeign.EffectiveCorrectionAPIKey(); got != "" {
		t.Fatalf("gemini empty llm base_url + foreign correction base_url leaked API key: %q", got)
	}

	// Same provider (gemini) with empty llm base_url and canonical AI Studio correction base_url -> same origin, inherits key.
	cSameCanon := Config{
		LLMProvider:       CloudProviderGemini,
		LLMBaseURL:        "",
		LLMAPIKey:         "AIza-secret",
		LLMModel:          "gemini-2.5-flash",
		CorrectionBaseURL: "https://generativelanguage.googleapis.com",
	}
	if got := cSameCanon.EffectiveCorrectionAPIKey(); got != "AIza-secret" {
		t.Fatalf("gemini canonical AI Studio origin should inherit key, got %q", got)
	}
}
