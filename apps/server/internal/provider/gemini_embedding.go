package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"google.golang.org/genai"
)

type GeminiEmbeddingConfig struct {
	BaseURL              string
	APIKey               string
	Model                string
	BatchSize            int
	OutputDimensionality int
	HTTPClient           *http.Client
}

type GeminiEmbedding struct {
	sdk                  *genai.Client
	apiKey               string
	model                string
	batchSize            int
	outputDimensionality int
}

func NewGeminiEmbedding(cfg GeminiEmbeddingConfig) (*GeminiEmbedding, error) {
	// Reject empty API key before calling genai.NewClient so the SDK never silently
	// falls back to host GEMINI_API_KEY / GOOGLE_API_KEY environment variables.
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("gemini embedding API key is required")
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL != "" {
		if _, err := validateBaseURL(baseURL); err != nil {
			return nil, fmt.Errorf("gemini embedding %w", err)
		}
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("gemini embedding model is required")
	}
	if cfg.OutputDimensionality < 0 {
		return nil, errors.New("gemini embedding output_dimensionality must be >= 0")
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = defaultEmbeddingBatchSize
	}
	sdkClient, err := newGeminiSDKClient(baseURL, apiKey, defaultEmbeddingTimeout, cfg.HTTPClient)
	if err != nil {
		return nil, fmt.Errorf("init gemini embedding client: %w", err)
	}
	return &GeminiEmbedding{
		sdk:                  sdkClient,
		apiKey:               apiKey,
		model:                model,
		batchSize:            batchSize,
		outputDimensionality: cfg.OutputDimensionality,
	}, nil
}

func (c *GeminiEmbedding) ProviderName() string {
	return ProviderGemini
}

func (c *GeminiEmbedding) ModelName() string {
	return c.model
}

func (c *GeminiEmbedding) Embed(ctx context.Context, texts []string) (EmbeddingResult, error) {
	if len(texts) == 0 {
		return EmbeddingResult{Model: c.model}, nil
	}

	start := time.Now()
	vectors := make([][]float32, 0, len(texts))
	var (
		dim        int
		totalUsage UsageMetadata
	)

	finalizeUsage := func() UsageMetadata {
		u := totalUsage
		u.Provider = ProviderGemini
		u.Model = c.model
		u.LatencyMs = time.Since(start).Milliseconds()
		return u
	}

	var embedCfg *genai.EmbedContentConfig
	if c.outputDimensionality > 0 {
		embedCfg = &genai.EmbedContentConfig{
			OutputDimensionality: new(int32(c.outputDimensionality)),
		}
	}

	for startIdx := 0; startIdx < len(texts); startIdx += c.batchSize {
		end := min(len(texts), startIdx+c.batchSize)
		batch := texts[startIdx:end]

		contents := make([]*genai.Content, len(batch))
		for i, txt := range batch {
			contents[i] = genai.NewContentFromText(txt, genai.RoleUser)
		}

		meta := &geminiHTTPMeta{}
		callCtx := context.WithValue(ctx, geminiHTTPMetaKey{}, meta)
		resp, err := c.sdk.Models.EmbedContent(callCtx, c.model, contents, embedCfg)
		if err != nil {
			normErr := normalizeGeminiError(err, "gemini_embedding", meta, c.apiKey)
			if _, isAPI := errors.AsType[*APIError](normErr); isAPI {
				return EmbeddingResult{Model: c.model, Usage: finalizeUsage()}, normErr
			}
			return EmbeddingResult{Model: c.model, Usage: finalizeUsage()}, fmt.Errorf("gemini embedding request failed: %w", normErr)
		}

		if resp == nil || len(resp.Embeddings) != len(batch) {
			got := 0
			if resp != nil {
				got = len(resp.Embeddings)
			}
			return EmbeddingResult{Model: c.model, Usage: finalizeUsage()}, fmt.Errorf("embedding response count mismatch: got %d, want %d", got, len(batch))
		}

		// AI Studio REST typically omits embedding token counts, so InputTokens may stay 0.
		var statsTokens int64
		for i, emb := range resp.Embeddings {
			if emb == nil || len(emb.Values) == 0 {
				return EmbeddingResult{Model: c.model, Usage: finalizeUsage()}, fmt.Errorf("embedding vector at index %d is empty", startIdx+i)
			}
			if emb.Statistics != nil && emb.Statistics.TokenCount > 0 && !math.IsNaN(float64(emb.Statistics.TokenCount)) && !math.IsInf(float64(emb.Statistics.TokenCount), 0) {
				statsTokens += int64(math.Round(float64(emb.Statistics.TokenCount)))
			}
			if dim == 0 {
				dim = len(emb.Values)
			} else if len(emb.Values) != dim {
				return EmbeddingResult{Model: c.model, Usage: finalizeUsage()}, fmt.Errorf("inconsistent embedding dimension at index %d: got %d, want %d", startIdx+i, len(emb.Values), dim)
			}
			vec := make([]float32, len(emb.Values))
			for j, v := range emb.Values {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return EmbeddingResult{Model: c.model, Usage: finalizeUsage()}, fmt.Errorf("non-finite embedding value at index %d[%d]", startIdx+i, j)
				}
				vec[j] = v
			}
			vectors = append(vectors, vec)
		}
		if resp.UsageMetadata != nil && resp.UsageMetadata.PromptTokenCount > 0 {
			totalUsage.InputTokens += int64(resp.UsageMetadata.PromptTokenCount)
		} else {
			totalUsage.InputTokens += statsTokens
		}
	}

	return EmbeddingResult{
		Model:   cmp.Or(c.model, ""),
		Dim:     dim,
		Vectors: vectors,
		Usage:   finalizeUsage(),
	}, nil
}
