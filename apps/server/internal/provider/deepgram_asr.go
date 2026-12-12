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
)

const maxDeepgramKeyterms = 100

func AppendDeepgramKeyterms(q url.Values, hotwords []string) {
	added := 0
	seen := make(map[string]struct{}, min(len(hotwords), maxDeepgramKeyterms))
	for _, raw := range hotwords {
		if added >= maxDeepgramKeyterms {
			break
		}
		term := strings.TrimSpace(raw)
		if term == "" {
			continue
		}
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		q.Add("keyterm", term)
		added++
	}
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

func (c *DeepgramASR) Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error) {
	if strings.TrimSpace(req.AudioPath) == "" {
		return nil, errors.New("audio path is required")
	}
	f, err := os.Open(req.AudioPath)
	if err != nil {
		return nil, fmt.Errorf("open audio file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat audio file: %w", err)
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
	AppendDeepgramKeyterms(q, req.Hotwords)
	endpoint.RawQuery = q.Encode()

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), f)
	if err != nil {
		return nil, fmt.Errorf("build deepgram request: %w", err)
	}
	httpReq.ContentLength = info.Size()
	httpReq.Header.Set("Authorization", "Token "+c.apiKey)
	httpReq.Header.Set("Content-Type", contentTypeForAudio(req.AudioPath))

	resp, err := c.client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("deepgram ASR request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &APIError{
			Provider:   "deepgram_asr",
			StatusCode: resp.StatusCode,
			Body:       readErrorBody(resp.Body),
		}
	}

	body, err := readBoundedBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read deepgram response: %w", err)
	}

	if !isJSONObject(body) {
		return nil, errors.New("decode deepgram response: expected JSON object")
	}

	var parsed deepgramResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode deepgram response: %w", err)
	}
	if hasNonNullJSONValue(parsed.Error) || hasNonNullJSONValue(parsed.ErrCode) || hasNonNullJSONValue(parsed.ErrMsg) {
		var parts []string
		for _, raw := range []jsontext.Value{parsed.ErrCode, parsed.ErrMsg, parsed.Error} {
			if hasNonNullJSONValue(raw) {
				parts = append(parts, string(bytes.TrimSpace(raw)))
			}
		}
		return nil, fmt.Errorf("deepgram ASR response error: %s", strings.Join(parts, ": "))
	}
	if parsed.Results == nil {
		return nil, errors.New("deepgram ASR response missing required results field")
	}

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
		return segments, nil
	}

	if len(parsed.Results.Channels) > 0 && len(parsed.Results.Channels[0].Alternatives) > 0 {
		alt := parsed.Results.Channels[0].Alternatives[0]
		if text := strings.TrimSpace(alt.Transcript); text != "" {
			return []ASRSegment{{
				StartMs:    0,
				EndMs:      secondsToMs(parsed.Metadata.Duration),
				Text:       text,
				Confidence: clampConfidence(alt.Confidence),
			}}, nil
		}
	}
	return nil, nil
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
	case ".flac":
		return "audio/flac"
	default:
		return "application/octet-stream"
	}
}
