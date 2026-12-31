package provider

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"google.golang.org/genai"
)

type geminiHTTPMetaKey struct{}

type geminiHTTPMeta struct {
	statusCode int
	retryAfter time.Duration
}

type geminiMetaTransport struct {
	base http.RoundTripper
}

func (t *geminiMetaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt := t.base
	if rt == nil {
		rt = http.DefaultTransport
	}
	resp, err := rt.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if meta, ok := req.Context().Value(geminiHTTPMetaKey{}).(*geminiHTTPMeta); ok && meta != nil {
		meta.statusCode = resp.StatusCode
		meta.retryAfter = ParseRetryAfter(resp.Header.Get("Retry-After"))
	}
	return resp, nil
}

func blockGeminiRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func newGeminiSDKClient(baseURL, apiKey string, timeout time.Duration, baseHTTPClient *http.Client) (*genai.Client, error) {
	var httpClient *http.Client
	if baseHTTPClient != nil {
		// Shallow-copy caller's client so we never mutate it while enforcing a strict
		// no-redirect policy that prevents forwarding custom x-goog-api-key headers
		// across origins (Go's stdlib only strips Authorization on cross-origin redirects).
		cloned := *baseHTTPClient
		cloned.Transport = &geminiMetaTransport{base: baseHTTPClient.Transport}
		cloned.CheckRedirect = blockGeminiRedirects
		httpClient = &cloned
	} else {
		httpClient = &http.Client{
			Timeout:       timeout,
			Transport:     &geminiMetaTransport{base: http.DefaultTransport},
			CheckRedirect: blockGeminiRedirects,
		}
	}

	// Always pass an explicit non-empty BaseURL so genai.NewClient never silently
	// falls back to host GOOGLE_GEMINI_BASE_URL env vars, keeping actual request
	// destinations aligned with canonical origin validation.
	resolvedBaseURL := cmp.Or(strings.TrimSpace(baseURL), DefaultGeminiBaseURL)
	httpOpts := genai.HTTPOptions{
		BaseURL: resolvedBaseURL,
		// Disable SDK's built-in 5-attempt automatic retries so server retry/budget accounting owns retries.
		RetryOptions: &genai.HTTPRetryOptions{
			Attempts: new(int32(1)),
		},
	}

	// BackendGeminiAPI + non-empty APIKey never performs network I/O during construction.
	return genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      apiKey,
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  httpClient,
		HTTPOptions: httpOpts,
	})
}

func normalizeGeminiError(err error, providerTag string, meta *geminiHTTPMeta, apiKey string) error {
	if err == nil {
		return nil
	}
	var (
		code    int
		message string
		status  string
		details []map[string]any
		matched bool
	)
	if apiErr, ok := errors.AsType[genai.APIError](err); ok {
		code = apiErr.Code
		message = apiErr.Message
		status = apiErr.Status
		details = apiErr.Details
		matched = true
	} else if apiErrPtr, ok := errors.AsType[*genai.APIError](err); ok && apiErrPtr != nil {
		code = apiErrPtr.Code
		message = apiErrPtr.Message
		status = apiErrPtr.Status
		details = apiErrPtr.Details
		matched = true
	}
	if !matched {
		return err
	}

	if code == 0 && meta != nil && meta.statusCode > 0 {
		code = meta.statusCode
	}
	var bodyParts []string
	if msg := strings.TrimSpace(message); msg != "" {
		bodyParts = append(bodyParts, msg)
	}
	if st := strings.TrimSpace(status); st != "" && !strings.Contains(strings.Join(bodyParts, " "), st) {
		bodyParts = append(bodyParts, "status="+st)
	}
	if len(details) > 0 {
		if rawDetails, mErr := json.Marshal(details); mErr == nil && len(rawDetails) > 0 {
			bodyParts = append(bodyParts, string(rawDetails))
		}
	}
	body := truncateErrorBody(strings.Join(bodyParts, "; "))
	if apiKey != "" {
		body = strings.ReplaceAll(body, apiKey, "[REDACTED]")
	}
	var retryAfter time.Duration
	if meta != nil {
		retryAfter = meta.retryAfter
	}
	return &APIError{
		Provider:   providerTag,
		StatusCode: code,
		Body:       body,
		RetryAfter: retryAfter,
	}
}

type GeminiLLMConfig struct {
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

type GeminiLLM struct {
	sdk                 *genai.Client
	apiKey              string
	model               string
	reasoningEffort     string
	temperature         *float64
	omitTemperature     bool
	topP                *float64
	maxCompletionTokens int
	maxTokens           int
	seed                *int
}

func NewGeminiLLM(cfg GeminiLLMConfig) (*GeminiLLM, error) {
	// Reject empty API key before calling genai.NewClient so the SDK never silently
	// falls back to host GEMINI_API_KEY / GOOGLE_API_KEY environment variables.
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, errors.New("gemini LLM API key is required")
	}
	baseURL := strings.TrimSpace(cfg.BaseURL)
	if baseURL != "" {
		if _, err := validateBaseURL(baseURL); err != nil {
			return nil, fmt.Errorf("gemini LLM %w", err)
		}
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, errors.New("gemini LLM model is required")
	}
	reasoningEffort, temperature, topP, err := validateLLMParams(
		"gemini LLM",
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
	sdkClient, err := newGeminiSDKClient(baseURL, apiKey, timeout, cfg.HTTPClient)
	if err != nil {
		return nil, fmt.Errorf("init gemini LLM client: %w", err)
	}
	return &GeminiLLM{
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

func (c *GeminiLLM) ProviderName() string {
	return ProviderGemini
}

func (c *GeminiLLM) ModelName() string {
	return c.model
}

func (c *GeminiLLM) Summarize(ctx context.Context, req SummarizeRequest) (SummarizeResult, error) {
	if len(req.Lines) == 0 {
		return SummarizeResult{}, nil
	}
	parts := []*genai.Part{genai.NewPartFromText(buildSummarizeUserPrompt(req))}
	rawJSON, usage, err := c.generateJSON(ctx, summarizeSystemPrompt, parts, 0.2, nil)
	if err != nil {
		return SummarizeResult{Usage: usage}, err
	}
	res, err := parseSummarizeJSON(rawJSON)
	if err != nil {
		return SummarizeResult{Usage: usage}, err
	}
	res.Usage = usage
	return res, nil
}

func (c *GeminiLLM) CorrectTranscript(ctx context.Context, req CorrectTranscriptRequest) (CorrectTranscriptResult, error) {
	if len(req.Window) == 0 {
		return CorrectTranscriptResult{}, nil
	}
	userPrompt := BuildCorrectUserPrompt(req)
	parts := []*genai.Part{genai.NewPartFromText(userPrompt)}
	if len(req.AudioData) > 0 {
		parts = append(parts, genai.NewPartFromBytes(req.AudioData, audioFormatToMIMEType(req.AudioFormat)))
		rawJSON, usage, err := c.generateJSON(ctx, CorrectAudioSystemPrompt, parts, 0, AudioRefinementOpsJSONSchema)
		if err != nil {
			return CorrectTranscriptResult{Usage: usage}, err
		}
		ops, err := ParseAudioRefinementOpsJSON(rawJSON)
		if err != nil {
			return CorrectTranscriptResult{Usage: usage}, err
		}
		return CorrectTranscriptResult{Ops: ops, Usage: usage}, nil
	}
	rawJSON, usage, err := c.generateJSON(ctx, CorrectSystemPrompt, parts, 0, nil)
	if err != nil {
		return CorrectTranscriptResult{Usage: usage}, err
	}
	edits, err := parseCorrectionJSON(rawJSON)
	if err != nil {
		return CorrectTranscriptResult{Usage: usage}, err
	}
	return CorrectTranscriptResult{Edits: edits, Usage: usage}, nil
}

func (c *GeminiLLM) GenerateDigest(ctx context.Context, req DigestRequest) (DigestResult, error) {
	if len(req.Sessions) == 0 {
		return DigestResult{
			MainConclusions: []DigestItem{},
			FollowUps:       []DigestItem{},
			VoiceNotes:      []DigestItem{},
		}, nil
	}
	parts := []*genai.Part{genai.NewPartFromText(buildDigestUserPrompt(req))}
	rawJSON, usage, err := c.generateJSON(ctx, digestSystemPrompt, parts, 0.2, nil)
	if err != nil {
		return DigestResult{Usage: usage}, err
	}
	res, err := parseDigestJSON(rawJSON, req)
	if err != nil {
		return DigestResult{Usage: usage}, err
	}
	res.Usage = usage
	return res, nil
}

func (c *GeminiLLM) RelistenAudio(ctx context.Context, req RelistenRequest) (RelistenResult, error) {
	if len(req.AudioData) == 0 {
		return RelistenResult{}, errors.New("relisten audio data is empty")
	}
	if strings.TrimSpace(req.Question) == "" {
		return RelistenResult{}, errors.New("relisten question is required")
	}
	parts := []*genai.Part{
		genai.NewPartFromText(buildRelistenUserPrompt(req)),
		genai.NewPartFromBytes(req.AudioData, audioFormatToMIMEType(req.AudioFormat)),
	}
	rawJSON, usage, err := c.generateJSON(ctx, relistenSystemPrompt, parts, 0, nil)
	if err != nil {
		return RelistenResult{Usage: usage}, err
	}
	res, err := parseRelistenJSON(rawJSON)
	if err != nil {
		return RelistenResult{Usage: usage}, err
	}
	res.Usage = usage
	return res, nil
}

// Probe sends a minimal JSON generation request to verify Gemini AI Studio connectivity,
// API key validity, and model availability. When audioData is non-empty, it attaches
// native inline audio bytes (defaulting to audio/ogg).
func (c *GeminiLLM) Probe(ctx context.Context, audioData []byte, audioFormat string) error {
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var parts []*genai.Part
	if len(audioData) > 0 {
		parts = []*genai.Part{
			genai.NewPartFromText(probeAudioUserPrompt),
			genai.NewPartFromBytes(audioData, audioFormatToMIMEType(audioFormat)),
		}
	} else {
		parts = []*genai.Part{genai.NewPartFromText("ping")}
	}
	_, _, err := c.generateJSON(probeCtx, probeSystemPrompt, parts, 0, nil)
	if err != nil {
		if apiErr, ok := errors.AsType[*APIError](err); ok && c.apiKey != "" {
			apiErr.Body = strings.ReplaceAll(apiErr.Body, c.apiKey, "[REDACTED]")
		}
		return err
	}
	return nil
}

// buildGeminiThinkingConfig maps reasoning_effort to Gemini's generation-specific
// ThinkingConfig without ever setting both ThinkingLevel and ThinkingBudget.
func buildGeminiThinkingConfig(model, reasoningEffort string) *genai.ThinkingConfig {
	effort := strings.ToLower(strings.TrimSpace(reasoningEffort))
	if effort == "" {
		return nil
	}
	tail := strings.ToLower(strings.TrimSpace(model))
	if idx := strings.LastIndexByte(tail, '/'); idx >= 0 {
		tail = tail[idx+1:]
	}

	if strings.HasPrefix(tail, "gemini-3") {
		var level genai.ThinkingLevel
		switch effort {
		case "none", "minimal":
			level = genai.ThinkingLevelMinimal
		case "low":
			level = genai.ThinkingLevelLow
		case "medium":
			level = genai.ThinkingLevelMedium
		case "high":
			level = genai.ThinkingLevelHigh
		case "xhigh", "max":
			level = genai.ThinkingLevelXhigh
		default:
			return nil
		}
		return &genai.ThinkingConfig{ThinkingLevel: level}
	}

	// Gemini 2.5 family (and other budget-based Gemini models): use ThinkingBudget only.
	// Note: gemini-2.5-pro rejects ThinkingBudget=0 with HTTP 400 (minimum supported budget is 128).
	var budget int32
	switch effort {
	case "none":
		if strings.HasPrefix(tail, "gemini-2.5-pro") {
			budget = 128
		} else {
			budget = 0
		}
	case "minimal":
		budget = 512
	case "low":
		budget = 1024
	case "medium":
		budget = 8192
	case "high":
		budget = 16384
	case "xhigh", "max":
		budget = 24576
	default:
		return nil
	}
	return &genai.ThinkingConfig{ThinkingBudget: new(budget)}
}

func extractGeminiUsage(meta *genai.GenerateContentResponseUsageMetadata, model string) UsageMetadata {
	u := UsageMetadata{
		Provider: ProviderGemini,
		Model:    model,
	}
	if meta == nil {
		return u
	}
	var audioIn int64
	for _, d := range meta.PromptTokensDetails {
		if d != nil && d.Modality == genai.MediaModalityAudio && d.TokenCount > 0 {
			audioIn += int64(d.TokenCount)
		}
	}
	promptTotal := max(int64(0), int64(meta.PromptTokenCount))
	u.AudioInputTokens = audioIn
	u.InputTokens = max(int64(0), promptTotal-audioIn)
	u.OutputTokens = max(int64(0), int64(meta.CandidatesTokenCount))
	u.ReasoningTokens = max(int64(0), int64(meta.ThoughtsTokenCount))
	u.CachedTokens = max(int64(0), int64(meta.CachedContentTokenCount))
	return u
}

func (c *GeminiLLM) generateJSON(
	ctx context.Context,
	systemPrompt string,
	userParts []*genai.Part,
	defaultTemp float64,
	responseJSONSchema any,
) (string, UsageMetadata, error) {
	start := time.Now()
	meta := &geminiHTTPMeta{}
	callCtx := context.WithValue(ctx, geminiHTTPMetaKey{}, meta)

	genCfg := &genai.GenerateContentConfig{
		ResponseMIMEType:      "application/json",
		AutomaticContinuation: new(false),
	}
	if strings.TrimSpace(systemPrompt) != "" {
		genCfg.SystemInstruction = &genai.Content{
			Parts: []*genai.Part{genai.NewPartFromText(systemPrompt)},
		}
	}
	if responseJSONSchema != nil {
		genCfg.ResponseJsonSchema = responseJSONSchema
	}
	if !c.omitTemperature {
		if c.temperature != nil {
			genCfg.Temperature = new(float32(*c.temperature))
		} else {
			genCfg.Temperature = new(float32(defaultTemp))
		}
	}
	if c.topP != nil {
		genCfg.TopP = new(float32(*c.topP))
	}
	if c.maxCompletionTokens > 0 {
		genCfg.MaxOutputTokens = int32(c.maxCompletionTokens)
	} else if c.maxTokens > 0 {
		genCfg.MaxOutputTokens = int32(c.maxTokens)
	}
	if c.seed != nil {
		genCfg.Seed = new(int32(*c.seed))
	}
	if thinkingCfg := buildGeminiThinkingConfig(c.model, c.reasoningEffort); thinkingCfg != nil {
		genCfg.ThinkingConfig = thinkingCfg
	}

	contents := []*genai.Content{genai.NewContentFromParts(userParts, genai.RoleUser)}
	resp, err := c.sdk.Models.GenerateContent(callCtx, c.model, contents, genCfg)
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		usage := UsageMetadata{
			Provider:  ProviderGemini,
			Model:     c.model,
			LatencyMs: latencyMs,
		}
		normErr := normalizeGeminiError(err, "gemini_llm", meta, c.apiKey)
		if _, isAPI := errors.AsType[*APIError](normErr); isAPI {
			return "", usage, normErr
		}
		return "", usage, fmt.Errorf("gemini LLM request failed: %w", normErr)
	}

	resolvedModel := c.model
	var respUsage *genai.GenerateContentResponseUsageMetadata
	if resp != nil {
		if mv := strings.TrimSpace(resp.ModelVersion); mv != "" {
			resolvedModel = mv
		}
		respUsage = resp.UsageMetadata
	}
	usage := extractGeminiUsage(respUsage, resolvedModel)
	usage.LatencyMs = latencyMs

	if resp == nil || len(resp.Candidates) == 0 {
		return "", usage, errors.New("gemini LLM response contained no candidates")
	}

	rawJSON, err := extractJSONObjectText(resp.Text())
	if err != nil {
		return "", usage, err
	}
	return rawJSON, usage, nil
}
