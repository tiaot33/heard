package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/shared"
)

type OpenAICompatLLMConfig struct {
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

type OpenAICompatLLM struct {
	sdk                 openai.Client
	apiKey              string
	model               string
	reasoningEffort     string
	temperature         *float64
	omitTemperature     bool
	topP                *float64
	maxCompletionTokens int
	maxTokens           int
	seed                *int
	omitAutoTemp        atomic.Bool
}

func isOpenAIReasoningModel(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndexByte(m, '/'); idx >= 0 {
		m = m[idx+1:]
	}
	for _, prefix := range []string{"gpt-6", "gpt-5"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") || strings.HasPrefix(m, prefix+".") {
			return true
		}
	}
	for _, prefix := range []string{"o1", "o3", "o4"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") {
			return true
		}
	}
	return false
}

func buildOpenAISDKClient(baseRaw, apiKey string, timeout time.Duration, baseHTTPClient *http.Client) (openai.Client, error) {
	u, err := validateBaseURL(baseRaw)
	if err != nil {
		return openai.Client{}, err
	}
	rawQuery := u.RawQuery
	cleanURL := u.Clone()
	cleanURL.RawQuery = ""
	baseStr := cleanURL.String()
	if !strings.HasSuffix(baseStr, "/") {
		baseStr += "/"
	}

	httpClient := baseHTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: timeout}
	}

	opts := []option.RequestOption{
		option.WithBaseURL(baseStr),
		option.WithAPIKey(apiKey),
		option.WithHTTPClient(httpClient),
		option.WithMaxRetries(0),
		option.WithUnsafeAllowHTTP(),
		option.WithMiddleware(func(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
			resp, err := next(req)
			if err != nil || resp == nil {
				return resp, err
			}
			// Third-party OpenAI-compatible gateways occasionally omit or send non-standard
			// Content-Type headers (e.g. text/plain, text/json, application/octet-stream) on
			// JSON responses; these endpoints always return JSON, so normalize 2xx headers
			// for openai-go/v3 decoding while preserving strict JSON/body validation below.
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
				if !strings.Contains(ct, "application/json") && !strings.Contains(ct, "+json") {
					resp.Header.Set("Content-Type", "application/json")
				}
			}
			return resp, nil
		}),
	}
	if rawQuery != "" {
		values, parseErr := url.ParseQuery(rawQuery)
		if parseErr != nil {
			return openai.Client{}, fmt.Errorf("invalid base URL query string: %w", parseErr)
		}
		keys := make([]string, 0, len(values))
		for k := range values {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			for _, v := range values[k] {
				opts = append(opts, option.WithQueryAdd(k, v))
			}
		}
	}
	return openai.NewClient(opts...), nil
}

func normalizeOpenAIAPIError(err error, httpResp *http.Response, providerTag string) (*APIError, bool) {
	if apiErr, ok := errors.AsType[*openai.Error](err); ok && apiErr != nil {
		rawBody := strings.TrimSpace(apiErr.RawJSON())
		if rawBody == "" && apiErr.Response != nil && apiErr.Response.Body != nil {
			rawBody = readErrorBody(apiErr.Response.Body)
		}
		if rawBody == "" {
			rawBody = strings.TrimSpace(apiErr.Message)
		}
		var retryAfter time.Duration
		if apiErr.Response != nil {
			retryAfter = ParseRetryAfter(apiErr.Response.Header.Get("Retry-After"))
		}
		return &APIError{
			Provider:   providerTag,
			StatusCode: apiErr.StatusCode,
			Body:       truncateErrorBody(rawBody),
			RetryAfter: retryAfter,
		}, true
	}
	if httpResp != nil && (httpResp.StatusCode < 200 || httpResp.StatusCode >= 300) {
		var body string
		if httpResp.Body != nil {
			body = readErrorBody(httpResp.Body)
		}
		return &APIError{
			Provider:   providerTag,
			StatusCode: httpResp.StatusCode,
			Body:       body,
			RetryAfter: ParseRetryAfter(httpResp.Header.Get("Retry-After")),
		}, true
	}
	return nil, false
}

func NewOpenAICompatLLM(cfg OpenAICompatLLMConfig) (*OpenAICompatLLM, error) {
	if _, err := validateBaseURL(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("openai_compat LLM %w", err)
	}
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("openai_compat LLM API key is required")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("openai_compat LLM model is required")
	}
	reasoningEffort, temperature, topP, err := validateLLMParams(
		"openai_compat LLM",
		cfg.ReasoningEffort,
		cfg.Temperature,
		cfg.OmitTemperature,
		cfg.TopP,
		cfg.MaxCompletionTokens,
		cfg.MaxTokens,
		cfg.Timeout,
	)
	if err != nil {
		return nil, err
	}
	var seed *int
	if cfg.Seed != nil {
		seed = new(*cfg.Seed)
	}
	timeout := cmp.Or(cfg.Timeout, defaultLLMTimeout)
	sdkClient, err := buildOpenAISDKClient(cfg.BaseURL, apiKey, timeout, cfg.HTTPClient)
	if err != nil {
		return nil, fmt.Errorf("openai_compat LLM %w", err)
	}
	return &OpenAICompatLLM{
		sdk:                 sdkClient,
		apiKey:              apiKey,
		model:               model,
		reasoningEffort:     reasoningEffort,
		temperature:         temperature,
		omitTemperature:     cfg.OmitTemperature,
		topP:                topP,
		maxCompletionTokens: cfg.MaxCompletionTokens,
		maxTokens:           cfg.MaxTokens,
		seed:                seed,
	}, nil
}

type openAIChatResponse struct {
	Error   jsontext.Value  `json:"error"`
	Model   string          `json:"model"`
	Usage   *openAIUsageRaw `json:"usage"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func (c *OpenAICompatLLM) ProviderName() string {
	return ProviderOpenAICompat
}

func (c *OpenAICompatLLM) ModelName() string {
	return c.model
}

func (c *OpenAICompatLLM) Summarize(ctx context.Context, req SummarizeRequest) (SummarizeResult, error) {
	if len(req.Lines) == 0 {
		return SummarizeResult{}, nil
	}

	userMsg := openai.UserMessage(buildSummarizeUserPrompt(req))
	rawJSON, usage, err := c.chatCompletionJSON(ctx, summarizeSystemPrompt, userMsg, 0.2)
	if err != nil {
		return SummarizeResult{Usage: usage}, err
	}
	sanitized, err := parseSummarizeJSON(rawJSON)
	if err != nil {
		return SummarizeResult{Usage: usage}, err
	}
	sanitized.Usage = usage
	return sanitized, nil
}

func (c *OpenAICompatLLM) CorrectTranscript(ctx context.Context, req CorrectTranscriptRequest) (CorrectTranscriptResult, error) {
	if len(req.Window) == 0 {
		return CorrectTranscriptResult{}, nil
	}

	userPrompt := BuildCorrectUserPrompt(req)
	if len(req.AudioData) > 0 {
		audioFormat := formatRelistenAudioFormat(req.AudioFormat)
		userMsg := openai.UserMessage([]openai.ChatCompletionContentPartUnionParam{
			openai.TextContentPart(userPrompt),
			openai.InputAudioContentPart(openai.ChatCompletionContentPartInputAudioInputAudioParam{
				Data:   base64.StdEncoding.EncodeToString(req.AudioData),
				Format: audioFormat,
			}),
		})
		rawJSON, usage, err := c.chatCompletionJSON(ctx, CorrectAudioSystemPrompt, userMsg, 0)
		if err != nil {
			return CorrectTranscriptResult{Usage: usage}, err
		}
		ops, err := ParseAudioRefinementOpsJSON(rawJSON)
		if err != nil {
			return CorrectTranscriptResult{Usage: usage}, err
		}
		return CorrectTranscriptResult{Ops: ops, Usage: usage}, nil
	}

	userMsg := openai.UserMessage(userPrompt)
	rawJSON, usage, err := c.chatCompletionJSON(ctx, CorrectSystemPrompt, userMsg, 0)
	if err != nil {
		return CorrectTranscriptResult{Usage: usage}, err
	}
	edits, err := parseCorrectionJSON(rawJSON)
	if err != nil {
		return CorrectTranscriptResult{Usage: usage}, err
	}
	return CorrectTranscriptResult{Edits: edits, Usage: usage}, nil
}

// Probe sends a minimal JSON completion request to verify connectivity, credentials,
// and model availability. When audioData is non-empty, it attaches an input_audio
// multimodal content part to verify audio-grounded correction support.
func (c *OpenAICompatLLM) Probe(ctx context.Context, audioData []byte, audioFormat string) error {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	userMsg := openai.UserMessage("ping")
	if len(audioData) > 0 {
		fmtName := formatRelistenAudioFormat(audioFormat)
		userMsg = openai.UserMessage([]openai.ChatCompletionContentPartUnionParam{
			openai.TextContentPart(probeAudioUserPrompt),
			openai.InputAudioContentPart(openai.ChatCompletionContentPartInputAudioInputAudioParam{
				Data:   base64.StdEncoding.EncodeToString(audioData),
				Format: fmtName,
			}),
		})
	}
	_, _, err := c.chatCompletionJSON(probeCtx, probeSystemPrompt, userMsg, 0)
	if err != nil {
		if apiErr, ok := errors.AsType[*APIError](err); ok && c.apiKey != "" {
			apiErr.Body = strings.ReplaceAll(apiErr.Body, c.apiKey, "[REDACTED]")
		}
		return err
	}
	return nil
}

func (c *OpenAICompatLLM) resolveTemperature(defaultTemp float64) (*float64, bool) {
	if c.omitTemperature {
		return nil, false
	}
	if c.temperature != nil {
		return new(*c.temperature), false
	}
	if c.omitAutoTemp.Load() {
		return nil, false
	}
	if c.reasoningEffort != "" && c.reasoningEffort != "none" {
		return nil, false
	}
	if c.reasoningEffort == "" && isOpenAIReasoningModel(c.model) {
		return nil, false
	}
	return new(defaultTemp), true
}

func isUnsupportedTemperatureError(body string) bool {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return false
	}
	var envelope struct {
		Error struct {
			Param   string `json:"param"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(trimmed), &envelope); err == nil {
		param := strings.ToLower(strings.TrimSpace(envelope.Error.Param))
		code := strings.ToLower(strings.TrimSpace(envelope.Error.Code))
		msg := strings.ToLower(envelope.Error.Message)
		if param == "temperature" {
			if code == "unsupported_value" || code == "unsupported_parameter" ||
				strings.Contains(msg, "does not support") ||
				strings.Contains(msg, "not supported") ||
				strings.Contains(msg, "only the default") {
				return true
			}
		}
	}
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, "temperature") && (strings.Contains(lower, "unsupported_value") ||
		strings.Contains(lower, "unsupported_parameter") ||
		strings.Contains(lower, "does not support") ||
		strings.Contains(lower, "is not supported") ||
		strings.Contains(lower, "only the default"))
}

func (c *OpenAICompatLLM) chatCompletionJSON(ctx context.Context, systemPrompt string, userMsg openai.ChatCompletionMessageParamUnion, defaultTemp float64) (string, UsageMetadata, error) {
	start := time.Now()
	temp, autoTemp := c.resolveTemperature(defaultTemp)
	rawJSON, usage, apiErr, err := c.doChatCompletionJSON(ctx, systemPrompt, userMsg, temp)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return "", usage, err
	}
	if apiErr != nil {
		if autoTemp && apiErr.StatusCode == http.StatusBadRequest && isUnsupportedTemperatureError(apiErr.Body) {
			c.omitAutoTemp.Store(true)
			retryJSON, retryUsage, retryAPIErr, retryErr := c.doChatCompletionJSON(ctx, systemPrompt, userMsg, nil)
			if retryErr != nil {
				retryUsage.LatencyMs = time.Since(start).Milliseconds()
				return "", retryUsage, retryErr
			}
			if retryAPIErr != nil {
				retryUsage.LatencyMs = time.Since(start).Milliseconds()
				return "", retryUsage, retryAPIErr
			}
			retryUsage.LatencyMs = time.Since(start).Milliseconds()
			return retryJSON, retryUsage, nil
		}
		usage.LatencyMs = time.Since(start).Milliseconds()
		return "", usage, apiErr
	}
	usage.LatencyMs = time.Since(start).Milliseconds()
	return rawJSON, usage, nil
}

func (c *OpenAICompatLLM) doChatCompletionJSON(ctx context.Context, systemPrompt string, userMsg openai.ChatCompletionMessageParamUnion, temperature *float64) (string, UsageMetadata, *APIError, error) {
	jsonFmt := shared.NewResponseFormatJSONObjectParam()
	params := openai.ChatCompletionNewParams{
		Model: shared.ChatModel(c.model),
		Messages: []openai.ChatCompletionMessageParamUnion{
			openai.SystemMessage(systemPrompt),
			userMsg,
		},
		ResponseFormat: openai.ChatCompletionNewParamsResponseFormatUnion{
			OfJSONObject: &jsonFmt,
		},
	}
	if c.reasoningEffort != "" {
		params.ReasoningEffort = shared.ReasoningEffort(c.reasoningEffort)
	}
	if temperature != nil {
		params.Temperature = openai.Float(*temperature)
	}
	if c.topP != nil {
		params.TopP = openai.Float(*c.topP)
	}
	if c.maxCompletionTokens > 0 {
		params.MaxCompletionTokens = openai.Int(int64(c.maxCompletionTokens))
	}
	if c.maxTokens > 0 {
		params.MaxTokens = openai.Int(int64(c.maxTokens))
	}
	if c.seed != nil {
		params.Seed = openai.Int(int64(*c.seed))
	}

	var httpResp *http.Response
	completion, err := c.sdk.Chat.Completions.New(ctx, params, option.WithResponseInto(&httpResp))
	if err != nil {
		if apiErr, ok := normalizeOpenAIAPIError(err, httpResp, "openai_compat_llm"); ok {
			return "", UsageMetadata{}, apiErr, nil
		}
		return "", UsageMetadata{}, nil, fmt.Errorf("openai_compat LLM request failed: %w", err)
	}
	if apiErr, ok := normalizeOpenAIAPIError(nil, httpResp, "openai_compat_llm"); ok {
		return "", UsageMetadata{}, apiErr, nil
	}
	if completion == nil {
		return "", UsageMetadata{}, nil, errors.New("decode LLM response: expected JSON object")
	}

	body := []byte(completion.RawJSON())
	if !isJSONObject(body) {
		return "", UsageMetadata{}, nil, errors.New("decode LLM response: expected JSON object")
	}

	var parsed openAIChatResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", UsageMetadata{}, nil, fmt.Errorf("decode LLM response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		return "", UsageMetadata{}, nil, fmt.Errorf("openai_compat LLM response error: %s", string(bytes.TrimSpace(parsed.Error)))
	}
	usage := extractOpenAIUsage(parsed.Usage)
	usage.Provider = ProviderOpenAICompat
	usage.Model = cmp.Or(strings.TrimSpace(parsed.Model), c.model)
	if len(parsed.Choices) == 0 {
		return "", usage, nil, errors.New("LLM response contained no choices")
	}

	rawJSON, err := extractJSONObjectText(parsed.Choices[0].Message.Content)
	if err != nil {
		return "", usage, nil, err
	}
	return rawJSON, usage, nil, nil
}
