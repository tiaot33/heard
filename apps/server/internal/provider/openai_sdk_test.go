package provider

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Test-only wire decoding helpers for existing provider_test.go assertions.
type openAIChatRequest struct {
	Model               string              `json:"model"`
	ReasoningEffort     string              `json:"reasoning_effort,omitempty"`
	Temperature         *float64            `json:"temperature,omitzero"`
	TopP                *float64            `json:"top_p,omitzero"`
	MaxCompletionTokens int                 `json:"max_completion_tokens,omitzero"`
	MaxTokens           int                 `json:"max_tokens,omitzero"`
	Seed                *int                `json:"seed,omitzero"`
	ResponseFormat      openAIResponseFmt   `json:"response_format"`
	Messages            []openAIChatMessage `json:"messages"`
}

type openAIResponseFmt struct {
	Type string `json:"type"`
}

type openAIChatInputAudio struct {
	Data   string `json:"data"`
	Format string `json:"format"`
}

type openAIChatContentPart struct {
	Type       string                `json:"type"`
	Text       string                `json:"text,omitempty"`
	InputAudio *openAIChatInputAudio `json:"input_audio,omitempty"`
}

type openAIChatMessage struct {
	Role    string                  `json:"role"`
	Content string                  `json:"content"`
	Parts   []openAIChatContentPart `json:"-"`
}

func (m *openAIChatMessage) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role    string         `json:"role"`
		Content jsontext.Value `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	m.Role = raw.Role
	m.Content = ""
	m.Parts = nil
	trimmed := bytes.TrimSpace(raw.Content)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '[' {
		var parts []openAIChatContentPart
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return err
		}
		m.Parts = parts
		return nil
	}
	var text string
	if err := json.Unmarshal(trimmed, &text); err != nil {
		return err
	}
	m.Content = text
	return nil
}

type openAIEmbeddingRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestOpenAISDKNoSilentRetriesAndRetryAfterAndNonLoopbackHTTP(t *testing.T) {
	ctx := t.Context()

	t.Run("max_retries_zero_and_retry_after_on_429_and_503", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "12")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded for key","type":"rate_limit_error"}}`))
		}))
		defer srv.Close()

		llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL: srv.URL + "/v1",
			APIKey:  "sk-retry-test",
			Model:   "gpt-4o-mini",
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatLLM: %v", err)
		}
		_, err = llm.Summarize(ctx, SummarizeRequest{
			Lines: []TranscriptLine{{Speaker: "[我]", Text: "测试不静默重试"}},
		})
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok {
			t.Fatalf("expected *APIError, got %T (%v)", err, err)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected exactly 1 HTTP request (WithMaxRetries(0)), got %d", calls.Load())
		}
		if apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != 12*time.Second {
			t.Fatalf("unexpected apiErr: %+v", apiErr)
		}
		if !strings.Contains(apiErr.Body, "rate limit exceeded") {
			t.Fatalf("expected raw response body preserved in APIError.Body, got %q", apiErr.Body)
		}

		// Embedding also disables retries and extracts Retry-After.
		calls.Store(0)
		emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
			BaseURL: srv.URL + "/v1",
			APIKey:  "sk-retry-test",
			Model:   "text-embedding-3-small",
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatEmbedding: %v", err)
		}
		_, err = emb.Embed(ctx, []string{"测试"})
		apiErr, ok = errors.AsType[*APIError](err)
		if !ok || calls.Load() != 1 || apiErr.RetryAfter != 12*time.Second {
			t.Fatalf("embedding 429: err=%v calls=%d", err, calls.Load())
		}
	})

	t.Run("non_loopback_plaintext_http_gateway_supported", func(t *testing.T) {
		var gotURL string
		var gotAuth string
		mockClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotURL = req.URL.String()
				gotAuth = req.Header.Get("Authorization")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"model":"gpt-4o-mini","choices":[{"message":{"content":"{\"summary\":\"内网网关摘要成功\"}"}}]}`)),
				}, nil
			}),
		}

		llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL:    "http://litellm:4000/v1?tenant=home",
			APIKey:     "sk-internal-gateway",
			Model:      "gpt-4o-mini",
			HTTPClient: mockClient,
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatLLM non-loopback http: %v", err)
		}
		res, err := llm.Summarize(ctx, SummarizeRequest{
			Lines: []TranscriptLine{{Speaker: "[我]", Text: "内网明文网关测试"}},
		})
		if err != nil {
			t.Fatalf("Summarize via non-loopback http: %v", err)
		}
		if res.Summary != "内网网关摘要成功" {
			t.Fatalf("Summary = %q", res.Summary)
		}
		if gotURL != "http://litellm:4000/v1/chat/completions?tenant=home" {
			t.Fatalf("request URL = %q, want http://litellm:4000/v1/chat/completions?tenant=home", gotURL)
		}
		if gotAuth != "Bearer sk-internal-gateway" {
			t.Fatalf("Authorization = %q", gotAuth)
		}
	})
}

func TestOpenAISDKHTTP200NullReturnsErrorWithoutPanic(t *testing.T) {
	ctx := t.Context()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("null"))
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-null-test",
		Model:   "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}
	if _, err := llm.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "[我]", Text: "测试 HTTP 200 null 不 panic"}},
	}); err == nil || !strings.Contains(err.Error(), "expected JSON object") {
		t.Fatalf("LLM HTTP 200 null err = %v, want expected JSON object error", err)
	}

	emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-null-test",
		Model:   "text-embedding-3-small",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}
	if _, err := emb.Embed(ctx, []string{"测试"}); err == nil || !strings.Contains(err.Error(), "expected JSON object") {
		t.Fatalf("Embedding HTTP 200 null err = %v, want expected JSON object error", err)
	}
}

func TestOpenAISDKAlternativeJSONContentTypes(t *testing.T) {
	ctx := t.Context()

	for _, ct := range []string{
		"application/json",
		"text/plain; charset=utf-8",
		"text/json",
		"application/octet-stream",
		"",
	} {
		t.Run("ct="+ct, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ct != "" {
					w.Header().Set("Content-Type", ct)
				} else {
					w.Header()["Content-Type"] = nil
				}
				switch r.URL.Path {
				case "/v1/chat/completions":
					_, _ = w.Write([]byte(`{"model":"gpt-4o-mini","choices":[{"message":{"content":"{\"summary\":\"兼容网关摘要\"}"}}]}`))
				case "/v1/embeddings":
					_, _ = w.Write([]byte(`{"model":"text-embedding-3-small","data":[{"index":0,"embedding":[0.25,0.75]}]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
				BaseURL: srv.URL + "/v1",
				APIKey:  "sk-ct-test",
				Model:   "gpt-4o-mini",
			})
			if err != nil {
				t.Fatalf("NewOpenAICompatLLM: %v", err)
			}
			sumRes, err := llm.Summarize(ctx, SummarizeRequest{
				Lines: []TranscriptLine{{Speaker: "[我]", Text: "测试非常规 Content-Type"}},
			})
			if err != nil || sumRes.Summary != "兼容网关摘要" {
				t.Fatalf("Summarize(ct=%q) = (%+v, %v)", ct, sumRes, err)
			}

			emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
				BaseURL: srv.URL + "/v1",
				APIKey:  "sk-ct-test",
				Model:   "text-embedding-3-small",
			})
			if err != nil {
				t.Fatalf("NewOpenAICompatEmbedding: %v", err)
			}
			embRes, err := emb.Embed(ctx, []string{"测试"})
			if err != nil || embRes.Dim != 2 || len(embRes.Vectors) != 1 {
				t.Fatalf("Embed(ct=%q) = (%+v, %v)", ct, embRes, err)
			}
		})
	}
}
