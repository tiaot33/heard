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
	endpointURL, err := buildEndpointURL(cfg.BaseURL, "/embeddings")
	if err != nil {
		return nil, fmt.Errorf("openai_compat embedding %w", err)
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
		endpoint:  endpointURL.String(),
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

type openAIEmbeddingItem struct {
	Index     *int       `json:"index"`
	Embedding []*float64 `json:"embedding"`
}

type openAIEmbeddingResponse struct {
	Error jsontext.Value        `json:"error"`
	Model string                `json:"model"`
	Data  []openAIEmbeddingItem `json:"data"`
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
		if batchModel != "" {
			if actualName == "" {
				actualName = batchModel
			} else if batchModel != actualName {
				return EmbeddingResult{}, fmt.Errorf("inconsistent embedding model across batches: got %q, want %q", batchModel, actualName)
			}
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

	if !isJSONObject(body) {
		return "", nil, errors.New("decode embedding response: expected JSON object")
	}

	var parsed openAIEmbeddingResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", nil, fmt.Errorf("decode embedding response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		return "", nil, fmt.Errorf("openai_compat embedding response error: %s", string(bytes.TrimSpace(parsed.Error)))
	}
	if len(parsed.Data) != len(batch) {
		return "", nil, fmt.Errorf("embedding response count mismatch: got %d, want %d", len(parsed.Data), len(batch))
	}

	for i, item := range parsed.Data {
		if item.Index == nil {
			return "", nil, fmt.Errorf("embedding item at position %d missing required index", i)
		}
	}

	slices.SortFunc(parsed.Data, func(a, b openAIEmbeddingItem) int {
		return cmp.Compare(*a.Index, *b.Index)
	})

	vecs := make([][]float32, len(batch))
	for i, item := range parsed.Data {
		if *item.Index != i {
			return "", nil, fmt.Errorf("invalid embedding index %d at sorted position %d", *item.Index, i)
		}
		if len(item.Embedding) == 0 {
			return "", nil, fmt.Errorf("embedding vector at index %d is empty", i)
		}
		vec := make([]float32, len(item.Embedding))
		for j, elem := range item.Embedding {
			if elem == nil {
				return "", nil, fmt.Errorf("null embedding value at index %d[%d]", i, j)
			}
			v64 := *elem
			v32 := float32(v64)
			if math.IsNaN(v64) || math.IsInf(v64, 0) || math.IsNaN(float64(v32)) || math.IsInf(float64(v32), 0) {
				return "", nil, fmt.Errorf("non-finite embedding value at index %d[%d]", i, j)
			}
			vec[j] = v32
		}
		vecs[i] = vec
	}
	return strings.TrimSpace(parsed.Model), vecs, nil
}
