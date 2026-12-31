package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
)

const defaultEmbeddingBatchSize = 32

type OpenAICompatEmbeddingConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	BatchSize  int
	HTTPClient *http.Client
}

type OpenAICompatEmbedding struct {
	sdk       openai.Client
	model     string
	batchSize int
}

func NewOpenAICompatEmbedding(cfg OpenAICompatEmbeddingConfig) (*OpenAICompatEmbedding, error) {
	if _, err := validateBaseURL(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("openai_compat embedding %w", err)
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("openai_compat embedding API key is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("openai_compat embedding model is required")
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = defaultEmbeddingBatchSize
	}
	sdkClient, err := buildOpenAISDKClient(cfg.BaseURL, apiKey, defaultEmbeddingTimeout, cfg.HTTPClient)
	if err != nil {
		return nil, fmt.Errorf("openai_compat embedding %w", err)
	}
	return &OpenAICompatEmbedding{
		sdk:       sdkClient,
		model:     model,
		batchSize: batchSize,
	}, nil
}

type openAIEmbeddingItem struct {
	Index     *int       `json:"index"`
	Embedding []*float64 `json:"embedding"`
}

type openAIEmbeddingResponse struct {
	Error jsontext.Value        `json:"error"`
	Model string                `json:"model"`
	Data  []openAIEmbeddingItem `json:"data"`
	Usage *openAIUsageRaw       `json:"usage"`
}

func (c *OpenAICompatEmbedding) ProviderName() string {
	return ProviderOpenAICompat
}

func (c *OpenAICompatEmbedding) ModelName() string {
	return c.model
}

func (c *OpenAICompatEmbedding) Embed(ctx context.Context, texts []string) (EmbeddingResult, error) {
	if len(texts) == 0 {
		return EmbeddingResult{Model: c.model}, nil
	}

	start := time.Now()
	vectors := make([][]float32, 0, len(texts))
	var (
		dim        int
		actualName string
		totalUsage UsageMetadata
	)

	finalizeUsage := func() UsageMetadata {
		u := totalUsage
		u.Provider = ProviderOpenAICompat
		u.Model = cmp.Or(actualName, c.model)
		u.LatencyMs = time.Since(start).Milliseconds()
		return u
	}

	for startIdx := 0; startIdx < len(texts); startIdx += c.batchSize {
		end := min(len(texts), startIdx+c.batchSize)
		batch := texts[startIdx:end]

		batchModel, batchVecs, batchUsage, err := c.embedBatch(ctx, batch)
		totalUsage.InputTokens += batchUsage.InputTokens
		totalUsage.CachedTokens += batchUsage.CachedTokens
		totalUsage.OutputTokens += batchUsage.OutputTokens
		totalUsage.ReasoningTokens += batchUsage.ReasoningTokens
		if batchModel != "" && actualName == "" {
			actualName = batchModel
		}
		if err != nil {
			return EmbeddingResult{
				Model: cmp.Or(actualName, c.model),
				Usage: finalizeUsage(),
			}, err
		}
		if batchModel != "" && batchModel != actualName {
			return EmbeddingResult{
				Model: cmp.Or(actualName, c.model),
				Usage: finalizeUsage(),
			}, fmt.Errorf("inconsistent embedding model across batches: got %q, want %q", batchModel, actualName)
		}
		for i, vec := range batchVecs {
			if len(vec) == 0 {
				return EmbeddingResult{Model: cmp.Or(actualName, c.model), Usage: finalizeUsage()}, fmt.Errorf("embedding vector at index %d is empty", startIdx+i)
			}
			if dim == 0 {
				dim = len(vec)
			} else if len(vec) != dim {
				return EmbeddingResult{Model: cmp.Or(actualName, c.model), Usage: finalizeUsage()}, fmt.Errorf("inconsistent embedding dimension at index %d: got %d, want %d", startIdx+i, len(vec), dim)
			}
			for j, v := range vec {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return EmbeddingResult{Model: cmp.Or(actualName, c.model), Usage: finalizeUsage()}, fmt.Errorf("non-finite embedding value at index %d[%d]", startIdx+i, j)
				}
			}
			vectors = append(vectors, vec)
		}
	}

	resolvedModel := cmp.Or(actualName, c.model)
	return EmbeddingResult{
		Model:   resolvedModel,
		Dim:     dim,
		Vectors: vectors,
		Usage:   finalizeUsage(),
	}, nil
}

func (c *OpenAICompatEmbedding) embedBatch(ctx context.Context, batch []string) (string, [][]float32, UsageMetadata, error) {
	var httpResp *http.Response
	resp, err := c.sdk.Embeddings.New(ctx, openai.EmbeddingNewParams{
		Model: openai.EmbeddingModel(c.model),
		Input: openai.EmbeddingNewParamsInputUnion{
			OfArrayOfStrings: batch,
		},
	}, option.WithResponseInto(&httpResp))
	if err != nil {
		if apiErr, ok := normalizeOpenAIAPIError(err, httpResp, "openai_compat_embedding"); ok {
			return "", nil, UsageMetadata{}, apiErr
		}
		return "", nil, UsageMetadata{}, fmt.Errorf("openai_compat embedding request failed: %w", err)
	}
	if apiErr, ok := normalizeOpenAIAPIError(nil, httpResp, "openai_compat_embedding"); ok {
		return "", nil, UsageMetadata{}, apiErr
	}
	if resp == nil {
		return "", nil, UsageMetadata{}, errors.New("decode embedding response: expected JSON object")
	}

	body := []byte(resp.RawJSON())
	if !isJSONObject(body) {
		return "", nil, UsageMetadata{}, errors.New("decode embedding response: expected JSON object")
	}

	var parsed openAIEmbeddingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", nil, UsageMetadata{}, fmt.Errorf("decode embedding response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		return "", nil, UsageMetadata{}, fmt.Errorf("openai_compat embedding response error: %s", string(bytes.TrimSpace(parsed.Error)))
	}
	batchModel := strings.TrimSpace(parsed.Model)
	batchUsage := extractOpenAIUsage(parsed.Usage)
	if len(parsed.Data) != len(batch) {
		return batchModel, nil, batchUsage, fmt.Errorf("embedding response count mismatch: got %d, want %d", len(parsed.Data), len(batch))
	}

	for i, item := range parsed.Data {
		if item.Index == nil {
			return batchModel, nil, batchUsage, fmt.Errorf("embedding item at position %d missing required index", i)
		}
	}

	slices.SortFunc(parsed.Data, func(a, b openAIEmbeddingItem) int {
		return cmp.Compare(*a.Index, *b.Index)
	})

	vecs := make([][]float32, len(batch))
	for i, item := range parsed.Data {
		if *item.Index != i {
			return batchModel, nil, batchUsage, fmt.Errorf("invalid embedding index %d at sorted position %d", *item.Index, i)
		}
		if len(item.Embedding) == 0 {
			return batchModel, nil, batchUsage, fmt.Errorf("embedding vector at index %d is empty", i)
		}
		vec := make([]float32, len(item.Embedding))
		for j, elem := range item.Embedding {
			if elem == nil {
				return batchModel, nil, batchUsage, fmt.Errorf("null embedding value at index %d[%d]", i, j)
			}
			v64 := *elem
			v32 := float32(v64)
			if math.IsNaN(v64) || math.IsInf(v64, 0) || math.IsNaN(float64(v32)) || math.IsInf(float64(v32), 0) {
				return batchModel, nil, batchUsage, fmt.Errorf("non-finite embedding value at index %d[%d]", i, j)
			}
			vec[j] = v32
		}
		vecs[i] = vec
	}
	return batchModel, vecs, batchUsage, nil
}
