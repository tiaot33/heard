package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	ProviderOpenAICompat = "openai_compat"
	ProviderGemini       = "gemini"
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com"
)

// NormalizeCloudProvider normalizes an optional cloud LLM/Embedding provider name,
// defaulting empty strings to openai_compat for 100% backward compatibility.
func NormalizeCloudProvider(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return ProviderOpenAICompat
	}
	return p
}

// IsValidCloudProvider reports whether raw is empty or a supported cloud LLM/Embedding provider.
func IsValidCloudProvider(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ProviderOpenAICompat, ProviderGemini:
		return true
	default:
		return false
	}
}

// LLMClient unifies the cloud LLM capabilities implemented by both OpenAICompatLLM
// and GeminiLLM without changing any existing top-level provider interfaces.
type LLMClient interface {
	LLMProvider
	TranscriptCorrector
	DigestProvider
	AudioRelistener
	ProviderIdentity
	Probe(ctx context.Context, audioData []byte, audioFormat string) error
}

type LLMClientConfig struct {
	Provider            string
	BaseURL             string
	APIKey              string
	Model               string
	ReasoningEffort     string
	Temperature         *float64
	OmitTemperature     bool
	TopP                *float64
	MaxCompletionTokens int
	MaxTokens           int
	Seed                *int
	Timeout             time.Duration
	HTTPClient          *http.Client
}

// NewLLMClient constructs the appropriate cloud LLM client for cfg.Provider
// ("openai_compat" by default, or "gemini" for native AI Studio SDK).
func NewLLMClient(cfg LLMClientConfig) (LLMClient, error) {
	switch NormalizeCloudProvider(cfg.Provider) {
	case ProviderOpenAICompat:
		return NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL:             cfg.BaseURL,
			APIKey:              cfg.APIKey,
			Model:               cfg.Model,
			ReasoningEffort:     cfg.ReasoningEffort,
			Temperature:         cfg.Temperature,
			OmitTemperature:     cfg.OmitTemperature,
			TopP:                cfg.TopP,
			MaxCompletionTokens: cfg.MaxCompletionTokens,
			MaxTokens:           cfg.MaxTokens,
			Seed:                cfg.Seed,
			Timeout:             cfg.Timeout,
			HTTPClient:          cfg.HTTPClient,
		})
	case ProviderGemini:
		return NewGeminiLLM(GeminiLLMConfig{
			BaseURL:             cfg.BaseURL,
			APIKey:              cfg.APIKey,
			Model:               cfg.Model,
			ReasoningEffort:     cfg.ReasoningEffort,
			Temperature:         cfg.Temperature,
			OmitTemperature:     cfg.OmitTemperature,
			TopP:                cfg.TopP,
			MaxCompletionTokens: cfg.MaxCompletionTokens,
			MaxTokens:           cfg.MaxTokens,
			Seed:                cfg.Seed,
			Timeout:             cfg.Timeout,
			HTTPClient:          cfg.HTTPClient,
		})
	default:
		return nil, fmt.Errorf("unsupported LLM provider %q (expected %s or %s)", cfg.Provider, ProviderOpenAICompat, ProviderGemini)
	}
}

type EmbeddingClientConfig struct {
	Provider             string
	BaseURL              string
	APIKey               string
	Model                string
	BatchSize            int
	OutputDimensionality int
	HTTPClient           *http.Client
}

// NewEmbeddingClient constructs the appropriate cloud Embedding client for cfg.Provider
// ("openai_compat" by default, or "gemini" for native AI Studio SDK).
func NewEmbeddingClient(cfg EmbeddingClientConfig) (EmbeddingProvider, error) {
	switch NormalizeCloudProvider(cfg.Provider) {
	case ProviderOpenAICompat:
		return NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
			BaseURL:    cfg.BaseURL,
			APIKey:     cfg.APIKey,
			Model:      cfg.Model,
			BatchSize:  cfg.BatchSize,
			HTTPClient: cfg.HTTPClient,
		})
	case ProviderGemini:
		return NewGeminiEmbedding(GeminiEmbeddingConfig{
			BaseURL:              cfg.BaseURL,
			APIKey:               cfg.APIKey,
			Model:                cfg.Model,
			BatchSize:            cfg.BatchSize,
			OutputDimensionality: cfg.OutputDimensionality,
			HTTPClient:           cfg.HTTPClient,
		})
	default:
		return nil, fmt.Errorf("unsupported embedding provider %q (expected %s or %s)", cfg.Provider, ProviderOpenAICompat, ProviderGemini)
	}
}
