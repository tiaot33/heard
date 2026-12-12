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
	"unicode/utf8"
)

const maxOpenAIHotwordPromptRunes = 800

func FormatOpenAIHotwordPrompt(basePrompt string, hotwords []string) string {
	base := strings.TrimSpace(basePrompt)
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
	if len(terms) == 0 {
		return base
	}

	var b strings.Builder
	usedRunes := 0
	if base != "" {
		baseRunes := utf8.RuneCountInString(base)
		if baseRunes >= maxOpenAIHotwordPromptRunes {
			return base
		}
		b.WriteString(base)
		usedRunes = baseRunes
	}
	for _, term := range terms {
		sep := ""
		sepRunes := 0
		if usedRunes > 0 {
			sep = ", "
			sepRunes = 2
		}
		termRunes := utf8.RuneCountInString(term)
		if usedRunes+sepRunes+termRunes > maxOpenAIHotwordPromptRunes {
			if usedRunes == 0 {
				runes := []rune(term)
				b.WriteString(string(runes[:maxOpenAIHotwordPromptRunes]))
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(term)
		usedRunes += sepRunes + termRunes
	}
	return b.String()
}

type OpenAICompatASRConfig struct {
	BaseURL        string
	APIKey         string
	Model          string
	Language       string
	ResponseFormat string
	HTTPClient     *http.Client
}

type OpenAICompatASR struct {
	endpoint       string
	apiKey         string
	model          string
	language       string
	responseFormat string
	client         *http.Client
}

func NewOpenAICompatASR(cfg OpenAICompatASRConfig) (*OpenAICompatASR, error) {
	endpointURL, err := buildEndpointURL(cfg.BaseURL, "/audio/transcriptions")
	if err != nil {
		return nil, fmt.Errorf("openai_compat ASR %w", err)
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("openai_compat ASR API key is required")
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("openai_compat ASR model is required")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultASRTimeout}
	}
	return &OpenAICompatASR{
		endpoint:       endpointURL.String(),
		apiKey:         strings.TrimSpace(cfg.APIKey),
		model:          strings.TrimSpace(cfg.Model),
		language:       strings.TrimSpace(cfg.Language),
		responseFormat: strings.TrimSpace(cfg.ResponseFormat),
		client:         client,
	}, nil
}

type openAIASRResponse struct {
	Error    jsontext.Value     `json:"error"`
	Text     *string            `json:"text"`
	Duration float64            `json:"duration"`
	Segments *[]openAIASRSegRaw `json:"segments"`
}

type openAIASRSegRaw struct {
	Start      float64  `json:"start"`
	End        float64  `json:"end"`
	Text       string   `json:"text"`
	Speaker    string   `json:"speaker"`
	AvgLogprob *float64 `json:"avg_logprob"`
	Confidence *float64 `json:"confidence"`
}

func (c *OpenAICompatASR) Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error) {
	if strings.TrimSpace(req.AudioPath) == "" {
		return nil, errors.New("audio path is required")
	}
	audioFile, err := os.Open(req.AudioPath)
	if err != nil {
		return nil, fmt.Errorf("open audio file: %w", err)
	}
	defer audioFile.Close()

	respFormat := c.responseFormat
	if respFormat == "" {
		if req.Diarize && strings.Contains(strings.ToLower(c.model), "diarize") {
			respFormat = "diarized_json"
		} else {
			respFormat = "verbose_json"
		}
	}
	lang := cmp.Or(strings.TrimSpace(req.Language), c.language)
	prompt := FormatOpenAIHotwordPrompt(req.Prompt, req.Hotwords)

	pr, pw := io.Pipe()
	bw := bufio.NewWriterSize(pw, 256*1024)
	mw := multipart.NewWriter(bw)

	go func() {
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
			if err := mw.Close(); err != nil {
				return err
			}
			return bw.Flush()
		}()
		_ = pw.CloseWithError(writeErr)
	}()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, pr)
	if err != nil {
		_ = pr.Close()
		return nil, fmt.Errorf("build openai_compat ASR request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("openai_compat ASR request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Provider:   "openai_compat_asr",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read openai_compat ASR response: %w", err)
	}

	if !isJSONObject(body) {
		return nil, errors.New("decode openai_compat ASR response: expected JSON object")
	}

	var parsed openAIASRResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode openai_compat ASR response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) {
		return nil, fmt.Errorf("openai_compat ASR response error: %s", strings.TrimSpace(string(bytes.TrimSpace(parsed.Error))))
	}
	if parsed.Text == nil && parsed.Segments == nil {
		return nil, errors.New("openai_compat ASR response missing required text or segments field")
	}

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
			return nil, nil
		}
		return []ASRSegment{{
			StartMs: 0,
			EndMs:   secondsToMs(parsed.Duration),
			Text:    text,
		}}, nil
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
		})
	}
	return segments, nil
}
