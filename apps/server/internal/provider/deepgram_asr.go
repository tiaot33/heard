package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxDeepgramHotwordTerms  = 100
	maxDeepgramKeytermTokens = 450
)

func deepgramHotwordParam(model string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	if lower == "nova-3" || strings.HasPrefix(lower, "nova-3-") ||
		lower == "flux" || strings.HasPrefix(lower, "flux-") {
		return "keyterm"
	}
	if lower == "nova-2" || strings.HasPrefix(lower, "nova-2-") ||
		lower == "nova" || lower == "nova-1" || strings.HasPrefix(lower, "nova-1-") ||
		lower == "enhanced" || strings.HasPrefix(lower, "enhanced-") ||
		lower == "base" || strings.HasPrefix(lower, "base-") {
		return "keywords"
	}
	if rest, ok := strings.CutPrefix(lower, "nova-"); ok && len(rest) > 0 && (rest[0] < '0' || rest[0] > '9') {
		return "keywords"
	}
	return ""
}

func estimateDeepgramKeytermTokens(term string) int {
	tokens := 0
	asciiRun := 0
	flushASCII := func() {
		if asciiRun > 0 {
			tokens += (asciiRun + 3) / 4
			asciiRun = 0
		}
	}
	for _, r := range term {
		if r < utf8.RuneSelf {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				asciiRun++
			} else {
				flushASCII()
			}
			continue
		}
		flushASCII()
		tokens += 2
	}
	flushASCII()
	return max(1, tokens)
}

func AppendDeepgramKeyterms(q url.Values, hotwords []string) {
	AppendDeepgramHotwords(q, "nova-3", hotwords)
}

func AppendDeepgramHotwords(q url.Values, model string, hotwords []string) {
	param := deepgramHotwordParam(model)
	if param == "" || len(hotwords) == 0 {
		return
	}

	existing := q[param]
	seen := make(map[string]struct{}, len(existing)+min(len(hotwords), maxDeepgramHotwordTerms))
	usedTerms := 0
	usedTokens := 0
	for _, raw := range existing {
		term := strings.TrimSpace(raw)
		if term == "" {
			continue
		}
		seen[term] = struct{}{}
		usedTerms++
		if param == "keyterm" {
			usedTokens += estimateDeepgramKeytermTokens(term)
		}
	}

	for _, raw := range hotwords {
		if usedTerms >= maxDeepgramHotwordTerms {
			break
		}
		term := strings.TrimSpace(raw)
		if term == "" {
			continue
		}
		if _, ok := seen[term]; ok {
			continue
		}
		if param == "keyterm" {
			termTokens := estimateDeepgramKeytermTokens(term)
			if usedTokens+termTokens > maxDeepgramKeytermTokens {
				break
			}
			usedTokens += termTokens
		}
		seen[term] = struct{}{}
		q.Add(param, term)
		usedTerms++
	}
}

func redactTransportError(err error) error {
	if err == nil {
		return nil
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		sanitizedURL := urlErr.URL
		if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil {
			parsed.RawQuery = ""
			parsed.ForceQuery = false
			sanitizedURL = parsed.String()
		} else if idx := strings.IndexByte(sanitizedURL, '?'); idx >= 0 {
			sanitizedURL = sanitizedURL[:idx]
		}
		return &url.Error{
			Op:  urlErr.Op,
			URL: sanitizedURL,
			Err: redactTransportError(urlErr.Err),
		}
	}
	return err
}

type DeepgramASRConfig struct {
	BaseURL    string
	APIKey     string
	Model      string
	Language   string
	HTTPClient *http.Client
}

type DeepgramASR struct {
	endpointURL *url.URL
	apiKey      string
	model       string
	language    string
	client      *http.Client
}

func NewDeepgramASR(cfg DeepgramASRConfig) (*DeepgramASR, error) {
	endpointURL, err := buildEndpointURL(cfg.BaseURL, "/v1/listen")
	if err != nil {
		return nil, fmt.Errorf("deepgram ASR %w", err)
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("deepgram ASR API key is required")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("deepgram ASR model is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultASRTimeout}
	}
	return &DeepgramASR{
		endpointURL: endpointURL,
		apiKey:      strings.TrimSpace(cfg.APIKey),
		model:       strings.TrimSpace(cfg.Model),
		language:    strings.TrimSpace(cfg.Language),
		client:      client,
	}, nil
}

type deepgramResults struct {
	Utterances []struct {
		Start      float64 `json:"start"`
		End        float64 `json:"end"`
		Confidence float64 `json:"confidence"`
		Transcript string  `json:"transcript"`
		Speaker    *int    `json:"speaker"`
	} `json:"utterances"`
	Channels []struct {
		Alternatives []struct {
			Transcript string  `json:"transcript"`
			Confidence float64 `json:"confidence"`
		} `json:"alternatives"`
	} `json:"channels"`
}

type deepgramResponse struct {
	ErrCode  jsontext.Value `json:"err_code"`
	ErrMsg   jsontext.Value `json:"err_msg"`
	Error    jsontext.Value `json:"error"`
	Metadata struct {
		Duration float64 `json:"duration"`
	} `json:"metadata"`
	Results *deepgramResults `json:"results"`
}

func (c *DeepgramASR) ProviderName() string {
	return "deepgram"
}

func (c *DeepgramASR) ModelName() string {
	return c.model
}

func (c *DeepgramASR) Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error) {
	res, err := c.TranscribeWithUsage(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Segments, nil
}

func (c *DeepgramASR) TranscribeWithUsage(ctx context.Context, req ASRRequest) (ASRResult, error) {
	start := time.Now()
	usage := UsageMetadata{
		Provider: "deepgram",
		Model:    c.model,
	}
	if strings.TrimSpace(req.AudioPath) == "" {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, errors.New("audio path is required")
	}
	f, err := os.Open(req.AudioPath)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("open audio file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("stat audio file: %w", err)
	}

	endpoint := c.endpointURL.Clone()
	q := endpoint.Query()
	q.Set("model", c.model)
	q.Set("diarize", strconv.FormatBool(req.Diarize))
	q.Set("utterances", "true")
	q.Set("smart_format", "true")
	if lang := cmp.Or(strings.TrimSpace(req.Language), c.language); lang != "" {
		q.Set("language", lang)
	}
	AppendDeepgramHotwords(q, c.model, req.Hotwords)
	endpoint.RawQuery = q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), f)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("build deepgram request: %w", redactTransportError(err))
	}
	httpReq.ContentLength = info.Size()
	httpReq.Header.Set("Authorization", "Token "+c.apiKey)
	httpReq.Header.Set("Content-Type", contentTypeForAudio(req.AudioPath))

	resp, err := c.client.Do(httpReq)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("deepgram ASR request failed: %w", redactTransportError(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, &APIError{
			Provider:   "deepgram_asr",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
			RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("read deepgram response: %w", err)
	}

	if !isJSONObject(body) {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, errors.New("decode deepgram response: expected JSON object")
	}

	var parsed deepgramResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("decode deepgram response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) || hasNonNullJSONValue(parsed.ErrCode) || hasNonNullJSONValue(parsed.ErrMsg) {
		var parts []string
		for _, raw := range []jsontext.Value{parsed.ErrCode, parsed.ErrMsg, parsed.Error} {
			if hasNonNullJSONValue(raw) {
				parts = append(parts, string(bytes.TrimSpace(raw)))
			}
		}
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, fmt.Errorf("deepgram ASR response error: %s", strings.Join(parts, ": "))
	}
	if parsed.Results == nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, errors.New("deepgram ASR response missing required results field")
	}

	usage.AudioDurationMs = secondsToMs(parsed.Metadata.Duration)
	usage.LatencyMs = time.Since(start).Milliseconds()

	if len(parsed.Results.Utterances) > 0 {
		segments := make([]ASRSegment, 0, len(parsed.Results.Utterances))
		for _, u := range parsed.Results.Utterances {
			text := strings.TrimSpace(u.Transcript)
			if text == "" {
				continue
			}
			startMs := secondsToMs(u.Start)
			endMs := max(startMs, secondsToMs(u.End))
			var spk string
			if u.Speaker != nil && *u.Speaker >= 0 {
				spk = fmt.Sprintf("spk_%d", *u.Speaker)
			}
			segments = append(segments, ASRSegment{
				StartMs:    startMs,
				EndMs:      endMs,
				Speaker:    spk,
				Text:       text,
				Confidence: clampConfidence(u.Confidence),
			})
		}
		return ASRResult{Segments: segments, Usage: usage}, nil
	}

	if len(parsed.Results.Channels) > 0 && len(parsed.Results.Channels[0].Alternatives) > 0 {
		alt := parsed.Results.Channels[0].Alternatives[0]
		if text := strings.TrimSpace(alt.Transcript); text != "" {
			return ASRResult{
				Segments: []ASRSegment{{
					StartMs:    0,
					EndMs:      secondsToMs(parsed.Metadata.Duration),
					Text:       text,
					Confidence: clampConfidence(alt.Confidence),
				}},
				Usage: usage,
			}, nil
		}
	}
	return ASRResult{Usage: usage}, nil
}

func contentTypeForAudio(audioPath string) string {
	switch strings.ToLower(filepath.Ext(audioPath)) {
	case ".wav":
		return "audio/wav"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".ogg", ".opus":
		return "audio/ogg"
	case ".webm":
		return "audio/webm"
	case ".flac":
		return "audio/flac"
	default:
		return "application/octet-stream"
	}
}
