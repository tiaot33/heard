package provider

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxOpenAIHotwordPromptRunes = 800
	maxWhisperPromptTokens      = 224
)

func openAIModelSupportsPrompt(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return lower != "gpt-4o-transcribe-diarize" && !strings.HasPrefix(lower, "gpt-4o-transcribe-diarize-")
}

func isWhisperModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "whisper")
}

func estimateWhisperTokens(s string) int {
	tokens := 0
	asciiRun := 0
	flushASCII := func() {
		if asciiRun > 0 {
			tokens += (asciiRun + 1) / 2
			asciiRun = 0
		}
	}
	for _, r := range s {
		if r < utf8.RuneSelf {
			if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == ',' {
				flushASCII()
				if r == ',' {
					tokens++
				}
			} else {
				asciiRun++
			}
			continue
		}
		flushASCII()
		tokens += utf8.RuneLen(r)
	}
	flushASCII()
	return tokens
}

func dedupeTrimmedHotwords(hotwords []string) []string {
	terms := make([]string, 0, len(hotwords))
	seen := make(map[string]struct{}, len(hotwords))
	for _, raw := range hotwords {
		term := strings.TrimSpace(raw)
		if term == "" {
			continue
		}
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		terms = append(terms, term)
	}
	return terms
}

func FormatOpenAIHotwordPrompt(basePrompt string, hotwords []string) string {
	return formatOpenAIHotwordPromptBounded(basePrompt, hotwords, maxOpenAIHotwordPromptRunes, 0)
}

func FormatOpenAIHotwordPromptForModel(model, basePrompt string, hotwords []string) string {
	if !openAIModelSupportsPrompt(model) {
		return ""
	}
	if isWhisperModel(model) {
		return formatOpenAIHotwordPromptBounded(basePrompt, hotwords, maxOpenAIHotwordPromptRunes, maxWhisperPromptTokens)
	}
	return formatOpenAIHotwordPromptBounded(basePrompt, hotwords, maxOpenAIHotwordPromptRunes, 0)
}

func needsHotwordQuoting(term string) bool {
	return strings.ContainsAny(term, ",，、;；\"\\'`“”‘’")
}

func formatOpenAIHotwordTerm(term string) string {
	cleaned := strings.ReplaceAll(term, "\r", " ")
	cleaned = strings.ReplaceAll(cleaned, "\n", " ")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return ""
	}
	if !needsHotwordQuoting(cleaned) {
		return cleaned
	}
	var b strings.Builder
	b.Grow(len(cleaned) + 4)
	b.WriteByte('"')
	for _, r := range cleaned {
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String()
}

func formatOpenAIHotwordPromptBounded(basePrompt string, hotwords []string, maxRunes, maxTokens int) string {
	base := strings.TrimSpace(basePrompt)
	terms := dedupeTrimmedHotwords(hotwords)
	if len(terms) == 0 {
		return base
	}

	var b strings.Builder
	usedRunes := 0
	usedTokens := 0
	if base != "" {
		baseRunes := utf8.RuneCountInString(base)
		baseTokens := 0
		if maxTokens > 0 {
			baseTokens = estimateWhisperTokens(base)
		}
		if baseRunes >= maxRunes || (maxTokens > 0 && baseTokens >= maxTokens) {
			return base
		}
		b.WriteString(base)
		usedRunes = baseRunes
		usedTokens = baseTokens
	}
	for _, rawTerm := range terms {
		term := formatOpenAIHotwordTerm(rawTerm)
		if term == "" {
			continue
		}
		sep := ""
		sepRunes := 0
		sepTokens := 0
		if usedRunes > 0 {
			sep = ", "
			sepRunes = 2
			if maxTokens > 0 {
				sepTokens = 1
			}
		}
		termRunes := utf8.RuneCountInString(term)
		termTokens := 0
		if maxTokens > 0 {
			termTokens = estimateWhisperTokens(term)
		}
		if usedRunes+sepRunes+termRunes > maxRunes || (maxTokens > 0 && usedTokens+sepTokens+termTokens > maxTokens) {
			if usedRunes == 0 {
				b.WriteString(truncateTermToBudget(term, maxRunes, maxTokens))
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(term)
		usedRunes += sepRunes + termRunes
		usedTokens += sepTokens + termTokens
	}
	return b.String()
}

func truncateTermToBudget(term string, maxRunes, maxTokens int) string {
	runes := []rune(term)
	if len(runes) > maxRunes {
		runes = runes[:maxRunes]
	}
	if maxTokens <= 0 {
		return string(runes)
	}
	for len(runes) > 0 && estimateWhisperTokens(string(runes)) > maxTokens {
		runes = runes[:len(runes)-1]
	}
	return string(runes)
}

type OpenAICompatASRConfig struct {
	ProviderName            string
	BaseURL                 string
	APIKey                  string
	AllowEmptyAPIKey        bool
	Model                   string
	Language                string
	ResponseFormat          string
	AlwaysDiarize           bool
	SupportsNearfieldFilter bool
	Timeout                 time.Duration
	HTTPClient              *http.Client
}

type OpenAICompatASR struct {
	providerName            string
	endpoint                string
	apiKey                  string
	model                   string
	language                string
	responseFormat          string
	alwaysDiarize           bool
	supportsNearfieldFilter bool
	client                  *http.Client
}

func NewOpenAICompatASR(cfg OpenAICompatASRConfig) (*OpenAICompatASR, error) {
	endpointURL, err := buildEndpointURL(cfg.BaseURL, "/audio/transcriptions")
	if err != nil {
		return nil, fmt.Errorf("openai_compat ASR %w", err)
	}
	if strings.TrimSpace(cfg.APIKey) == "" && !cfg.AllowEmptyAPIKey {
		return nil, errors.New("openai_compat ASR API key is required")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("openai_compat ASR model is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		timeout := cmp.Or(cfg.Timeout, defaultASRTimeout)
		client = &http.Client{Timeout: timeout}
	}
	return &OpenAICompatASR{
		providerName:            cmp.Or(strings.TrimSpace(cfg.ProviderName), "openai_compat"),
		endpoint:                endpointURL.String(),
		apiKey:                  strings.TrimSpace(cfg.APIKey),
		model:                   strings.TrimSpace(cfg.Model),
		language:                strings.TrimSpace(cfg.Language),
		responseFormat:          strings.TrimSpace(cfg.ResponseFormat),
		alwaysDiarize:           cfg.AlwaysDiarize,
		supportsNearfieldFilter: cfg.SupportsNearfieldFilter,
		client:                  client,
	}, nil
}

func (c *OpenAICompatASR) ProviderName() string {
	return c.providerName
}

func (c *OpenAICompatASR) ModelName() string {
	return c.model
}

type openAIASRResponse struct {
	Error    jsontext.Value     `json:"error"`
	Text     *string            `json:"text"`
	Duration float64            `json:"duration"`
	Usage    *openAIUsageRaw    `json:"usage"`
	Segments *[]openAIASRSegRaw `json:"segments"`
}

type openAIASRWordRaw struct {
	Text        string   `json:"text"`
	Word        string   `json:"word"`
	Start       *float64 `json:"start"`
	End         *float64 `json:"end"`
	StartMs     *int64   `json:"start_ms"`
	EndMs       *int64   `json:"end_ms"`
	Speaker     string   `json:"speaker"`
	Confidence  *float64 `json:"confidence"`
	Probability *float64 `json:"probability"`
	Score       *float64 `json:"score"`
}

type openAIASRSegRaw struct {
	Start      float64            `json:"start"`
	End        float64            `json:"end"`
	Text       string             `json:"text"`
	Speaker    string             `json:"speaker"`
	AvgLogprob *float64           `json:"avg_logprob"`
	Confidence *float64           `json:"confidence"`
	Words      []openAIASRWordRaw `json:"words"`
}

func parseOpenAIASRWords(rawWords []openAIASRWordRaw) []ASRWord {
	if len(rawWords) == 0 {
		return nil
	}
	words := make([]ASRWord, 0, len(rawWords))
	for _, rw := range rawWords {
		wordText := strings.TrimSpace(rw.Text)
		if wordText == "" {
			wordText = strings.TrimSpace(rw.Word)
		}
		if wordText == "" {
			continue
		}
		var startMs int64
		switch {
		case rw.StartMs != nil:
			startMs = max(int64(0), *rw.StartMs)
		case rw.Start != nil:
			if math.IsNaN(*rw.Start) || math.IsInf(*rw.Start, 0) {
				continue
			}
			startMs = secondsToMs(*rw.Start)
		default:
			continue
		}
		var endMs int64
		switch {
		case rw.EndMs != nil:
			endMs = max(startMs, *rw.EndMs)
		case rw.End != nil:
			if math.IsNaN(*rw.End) || math.IsInf(*rw.End, 0) {
				endMs = startMs
			} else {
				endMs = max(startMs, secondsToMs(*rw.End))
			}
		default:
			endMs = startMs
		}
		var conf float64
		switch {
		case rw.Confidence != nil:
			conf = clampConfidence(*rw.Confidence)
		case rw.Probability != nil:
			conf = clampConfidence(*rw.Probability)
		case rw.Score != nil:
			conf = clampConfidence(*rw.Score)
		}
		words = append(words, ASRWord{
			Text:       wordText,
			StartMs:    startMs,
			EndMs:      endMs,
			Speaker:    strings.TrimSpace(rw.Speaker),
			Confidence: conf,
		})
	}
	if len(words) == 0 {
		return nil
	}
	return words
}

func (c *OpenAICompatASR) Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error) {
	res, err := c.TranscribeWithUsage(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Segments, nil
}

func (c *OpenAICompatASR) TranscribeWithUsage(ctx context.Context, req ASRRequest) (ASRResult, error) {
	start := time.Now()
	baseUsage := UsageMetadata{
		Provider: c.providerName,
		Model:    c.model,
	}
	if strings.TrimSpace(req.AudioPath) == "" {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, errors.New("audio path is required")
	}
	audioFile, err := os.Open(req.AudioPath)
	if err != nil {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, fmt.Errorf("open audio file: %w", err)
	}
	defer audioFile.Close()

	respFormat := c.responseFormat
	if respFormat == "" {
		if req.Diarize && (c.alwaysDiarize || strings.Contains(strings.ToLower(c.model), "diarize")) {
			respFormat = "diarized_json"
		} else {
			respFormat = "verbose_json"
		}
	}
	lang := cmp.Or(strings.TrimSpace(req.Language), c.language)
	prompt := FormatOpenAIHotwordPromptForModel(c.model, req.Prompt, req.Hotwords)
	sendNearfieldFilter := c.supportsNearfieldFilter && req.NearfieldFilter

	pr, pw := io.Pipe()
	bw := bufio.NewWriterSize(pw, 256*1024)
	mw := multipart.NewWriter(bw)
	contentType := mw.FormDataContentType()

	var (
		pipeErr   error
		pipeWG    sync.WaitGroup
		closeOnce sync.Once
	)
	pipeWG.Go(func() {
		writeErr := func() error {
			part, err := mw.CreateFormFile("file", filepath.Base(req.AudioPath))
			if err != nil {
				return err
			}
			if _, err := io.Copy(part, audioFile); err != nil {
				return err
			}
			if err := mw.WriteField("model", c.model); err != nil {
				return err
			}
			if err := mw.WriteField("response_format", respFormat); err != nil {
				return err
			}
			if lang != "" {
				if err := mw.WriteField("language", lang); err != nil {
					return err
				}
			}
			if prompt != "" {
				if err := mw.WriteField("prompt", prompt); err != nil {
					return err
				}
			}
			if sendNearfieldFilter {
				if err := mw.WriteField("nearfield_filter", "true"); err != nil {
					return err
				}
			}
			if err := mw.Close(); err != nil {
				return err
			}
			return bw.Flush()
		}()
		pipeErr = writeErr
		_ = pw.CloseWithError(writeErr)
	})
	closePipe := func() {
		closeOnce.Do(func() {
			_ = pr.Close()
			pipeWG.Wait()
		})
	}
	defer closePipe()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, pr)
	if err != nil {
		closePipe()
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, fmt.Errorf("build openai_compat ASR request: %w", err)
	}
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	httpReq.Header.Set("Content-Type", contentType)

	resp, err := c.client.Do(httpReq)
	closePipe()
	if err != nil {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		if pipeErr != nil && !errors.Is(pipeErr, io.ErrClosedPipe) && ctx.Err() == nil {
			return ASRResult{Usage: baseUsage}, fmt.Errorf("openai_compat ASR stream failed: %w", pipeErr)
		}
		return ASRResult{Usage: baseUsage}, fmt.Errorf("openai_compat ASR request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, &APIError{
			Provider:   "openai_compat_asr",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, fmt.Errorf("read openai_compat ASR response: %w", err)
	}

	if !isJSONObject(body) {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, errors.New("decode openai_compat ASR response: expected JSON object")
	}

	var parsed openAIASRResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, fmt.Errorf("decode openai_compat ASR response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, fmt.Errorf("openai_compat ASR response error: %s", strings.TrimSpace(string(bytes.TrimSpace(parsed.Error))))
	}
	if parsed.Text == nil && parsed.Segments == nil {
		baseUsage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: baseUsage}, errors.New("openai_compat ASR response missing required text or segments field")
	}

	usage := extractOpenAIUsage(parsed.Usage)
	usage.Provider = c.providerName
	usage.Model = c.model
	if usage.AudioDurationMs == 0 && parsed.Duration > 0 {
		usage.AudioDurationMs = secondsToMs(parsed.Duration)
	}
	usage.LatencyMs = time.Since(start).Milliseconds()

	var rawSegs []openAIASRSegRaw
	if parsed.Segments != nil {
		rawSegs = *parsed.Segments
	}
	if len(rawSegs) == 0 {
		var text string
		if parsed.Text != nil {
			text = strings.TrimSpace(*parsed.Text)
		}
		if text == "" {
			return ASRResult{Usage: usage}, nil
		}
		return ASRResult{
			Segments: []ASRSegment{{
				StartMs: 0,
				EndMs:   secondsToMs(parsed.Duration),
				Text:    text,
			}},
			Usage: usage,
		}, nil
	}

	segments := make([]ASRSegment, 0, len(rawSegs))
	for _, raw := range rawSegs {
		text := strings.TrimSpace(raw.Text)
		if text == "" {
			continue
		}
		startMs := secondsToMs(raw.Start)
		endMs := max(startMs, secondsToMs(raw.End))
		var conf float64
		switch {
		case raw.Confidence != nil:
			conf = clampConfidence(*raw.Confidence)
		case raw.AvgLogprob != nil:
			conf = clampConfidence(math.Exp(*raw.AvgLogprob))
		}
		segments = append(segments, ASRSegment{
			StartMs:    startMs,
			EndMs:      endMs,
			Speaker:    strings.TrimSpace(raw.Speaker),
			Text:       text,
			Confidence: conf,
			Words:      parseOpenAIASRWords(raw.Words),
		})
	}
	return ASRResult{Segments: segments, Usage: usage}, nil
}
