package provider

import (
	"bytes"
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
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
	endpoint  string
	apiKey    string
	model     string
	batchSize int
	client    *http.Client
}

func NewOpenAICompatEmbedding(cfg OpenAICompatEmbeddingConfig) (*OpenAICompatEmbedding, error) {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		return nil, errors.New("openai_compat embedding base URL is required")
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("openai_compat embedding API key is required")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("openai_compat embedding model is required")
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = defaultEmbeddingBatchSize
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultEmbeddingTimeout}
	}
	return &OpenAICompatEmbedding{
		endpoint:  base + "/embeddings",
		apiKey:    strings.TrimSpace(cfg.APIKey),
		model:     strings.TrimSpace(cfg.Model),
		batchSize: batchSize,
		client:    client,
	}, nil
}

type openAIEmbeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type openAIEmbeddingResponse struct {
	Model string `json:"model"`
	Data  []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
}

func (c *OpenAICompatEmbedding) Embed(ctx context.Context, texts []string) (EmbeddingResult, error) {
	if len(texts) == 0 {
		return EmbeddingResult{Model: c.model}, nil
	}

	vectors := make([][]float32, 0, len(texts))
	var (
		dim        int
		actualName string
	)

	for start := 0; start < len(texts); start += c.batchSize {
		end := min(len(texts), start+c.batchSize)
		batch := texts[start:end]

		batchModel, batchVecs, err := c.embedBatch(ctx, batch)
		if err != nil {
			return EmbeddingResult{}, err
		}
		if actualName == "" && batchModel != "" {
			actualName = batchModel
		}
		for i, vec := range batchVecs {
			if len(vec) == 0 {
				return EmbeddingResult{}, fmt.Errorf("embedding vector at index %d is empty", start+i)
			}
			if dim == 0 {
				dim = len(vec)
			} else if len(vec) != dim {
				return EmbeddingResult{}, fmt.Errorf("inconsistent embedding dimension at index %d: got %d, want %d", start+i, len(vec), dim)
			}
			for j, v := range vec {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return EmbeddingResult{}, fmt.Errorf("non-finite embedding value at index %d[%d]", start+i, j)
				}
			}
			vectors = append(vectors, vec)
		}
	}

	return EmbeddingResult{
		Model:   cmp.Or(actualName, c.model),
		Dim:     dim,
		Vectors: vectors,
	}, nil
}

func (c *OpenAICompatEmbedding) embedBatch(ctx context.Context, batch []string) (string, [][]float32, error) {
	payload, err := json.Marshal(openAIEmbeddingRequest{
		Model: c.model,
		Input: batch,
	})
	if err != nil {
		return "", nil, fmt.Errorf("marshal embedding request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "", nil, fmt.Errorf("build embedding request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return "", nil, fmt.Errorf("openai_compat embedding request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, &APIError{
			Provider:   "openai_compat_embedding",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return "", nil, fmt.Errorf("read embedding response: %w", err)
	}

	var parsed openAIEmbeddingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", nil, fmt.Errorf("decode embedding response: %w", err)
	}
	if len(parsed.Data) != len(batch) {
		return "", nil, fmt.Errorf("embedding response count mismatch: got %d, want %d", len(parsed.Data), len(batch))
	}

	slices.SortFunc(parsed.Data, func(a, b struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	}) int {
		return cmp.Compare(a.Index, b.Index)
	})

	vecs := make([][]float32, len(batch))
	for i, item := range parsed.Data {
		if item.Index != i {
			return "", nil, fmt.Errorf("invalid embedding index %d at sorted position %d", item.Index, i)
		}
		vecs[i] = item.Embedding
	}
	return strings.TrimSpace(parsed.Model), vecs, nil
}
