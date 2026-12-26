package provider

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	defaultASRTimeout       = 5 * time.Minute
	defaultEmbeddingTimeout = 90 * time.Second
	defaultLLMTimeout       = 3 * time.Minute
	maxResponseBodyBytes    = 32 << 20
	maxErrorBodyBytes       = 4 << 10
)

type ASRRequest struct {
	AudioPath       string
	Language        string
	Diarize         bool
	NearfieldFilter bool
	Prompt          string
	Hotwords        []string
}

type ASRWord struct {
	Text       string  `json:"text"`
	StartMs    int64   `json:"start_ms"`
	EndMs      int64   `json:"end_ms"`
	Speaker    string  `json:"speaker,omitempty"`
	Confidence float64 `json:"confidence,omitzero"`
}

type ASRSegment struct {
	StartMs    int64     `json:"start_ms"`
	EndMs      int64     `json:"end_ms"`
	Speaker    string    `json:"speaker,omitempty"`
	Text       string    `json:"text"`
	Confidence float64   `json:"confidence,omitzero"`
	Words      []ASRWord `json:"words,omitempty"`
}

type ASRProvider interface {
	Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error)
}

type EmbeddingResult struct {
	Model   string
	Dim     int
	Vectors [][]float32
}

type EmbeddingProvider interface {
	Embed(ctx context.Context, texts []string) (EmbeddingResult, error)
}

type TranscriptLine struct {
	Speaker string `json:"speaker"`
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms"`
	Text    string `json:"text"`
}

type SummarizeRequest struct {
	ExistingTitle string
	SourceType    string
	SourceApp     string
	StartedAt     string
	DurationMs    int64
	ExistingTags  []string
	Speakers      []string
	Lines         []TranscriptLine
}

type SpeakerHint struct {
	SpeakerLabel string  `json:"speaker_label"`
	DisplayName  string  `json:"display_name"`
	Confidence   float64 `json:"confidence,omitzero"`
	Reason       string  `json:"reason,omitempty"`
}

type SummarizeResult struct {
	TitleSuggestion string        `json:"title_suggestion,omitempty"`
	Kind            string        `json:"kind,omitempty"`
	Summary         string        `json:"summary"`
	KeyConclusions  []string      `json:"key_conclusions"`
	Tags            []string      `json:"tags"`
	SpeakerHints    []SpeakerHint `json:"speaker_hints"`
}

type LLMProvider interface {
	Summarize(ctx context.Context, req SummarizeRequest) (SummarizeResult, error)
}

type CorrectionLine struct {
	Seq     int    `json:"seq"`
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
}

type GlossaryEntry struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type CorrectTranscriptRequest struct {
	SessionTitle    string
	SourceType      string
	SourceApp       string
	Tags            []string
	Speakers        []string
	Hotwords        []string
	SessionGlossary []GlossaryEntry
	ContextBefore   []CorrectionLine
	Window          []CorrectionLine
	ContextAfter    []CorrectionLine
	AudioData       []byte
	AudioFormat     string
}

type CorrectionEdit struct {
	Seq  int    `json:"seq"`
	From string `json:"from"`
	To   string `json:"to"`
}

type CorrectTranscriptResult struct {
	Edits []CorrectionEdit `json:"edits"`
}

type TranscriptCorrector interface {
	CorrectTranscript(ctx context.Context, req CorrectTranscriptRequest) (CorrectTranscriptResult, error)
}

type APIError struct {
	Provider   string
	StatusCode int
	Body       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("%s API error: status %d", e.Provider, e.StatusCode)
	}
	return fmt.Sprintf("%s API error: status %d: %s", e.Provider, e.StatusCode, e.Body)
}

func (e *APIError) IsRetryable() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode >= 500
}

// IsBackendUnavailable reports whether the HTTP status indicates a transiently
// unavailable or overloaded compute backend (as opposed to permanent data/auth
// errors like 400/401/403/413/415/422 or internal 500 bugs).
func (e *APIError) IsBackendUnavailable() bool {
	if e == nil {
		return false
	}
	switch e.StatusCode {
	case http.StatusRequestTimeout,
		http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

const (
	minRetryAfter = time.Second
	maxRetryAfter = 24 * time.Hour
)

// ParseRetryAfter parses an HTTP Retry-After header value in either
// delta-seconds or HTTP-date format. Returns 0 when absent, invalid, or in the past;
// valid positive values are overflow-safe and clamped to [1s, 24h].
func ParseRetryAfter(raw string) time.Duration {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		maxSecs := int64(maxRetryAfter / time.Second)
		if secs > maxSecs {
			return maxRetryAfter
		}
		return time.Duration(secs) * time.Second
	} else if errors.Is(err, strconv.ErrRange) {
		if strings.HasPrefix(trimmed, "-") {
			return 0
		}
		return maxRetryAfter
	}
	if ts, err := http.ParseTime(trimmed); err == nil {
		d := time.Until(ts)
		if d <= 0 {
			return 0
		}
		if d < minRetryAfter {
			return minRetryAfter
		}
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	return 0
}

func readErrorBody(r io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(r, maxErrorBodyBytes))
	raw = trimIncompleteTrailingUTF8(raw)
	return strings.TrimSpace(strings.ToValidUTF8(string(raw), "\uFFFD"))
}

func trimIncompleteTrailingUTF8(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && len(b)-i <= utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			return b
		}
	}
	return b
}

func buildEndpointURL(baseRaw, suffix string) (*url.URL, error) {
	trimmed := strings.TrimSpace(baseRaw)
	if trimmed == "" {
		return nil, errors.New("base URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("base URL must be a valid http(s) URL, got %q", baseRaw)
	}
	if strings.TrimSpace(u.Hostname()) == "" || strings.HasSuffix(u.Host, ":") {
		return nil, fmt.Errorf("base URL must contain a valid hostname, got %q", baseRaw)
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("base URL must have a valid port between 1 and 65535, got %q", baseRaw)
		}
	}
	if u.Fragment != "" {
		return nil, fmt.Errorf("base URL must not contain a URL fragment, got %q", baseRaw)
	}
	joined := u.Clone()
	joined.Path = strings.TrimRight(joined.Path, "/") + "/" + strings.TrimLeft(suffix, "/")
	joined.RawPath = ""
	return joined, nil
}

func hasNonNullJSONValue(raw jsontext.Value) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte(`""`))
}

func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{'
}

func readBoundedBody(r io.Reader) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxResponseBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxResponseBodyBytes {
		return nil, fmt.Errorf("response body exceeds %d byte limit", maxResponseBodyBytes)
	}
	return raw, nil
}

func secondsToMs(sec float64) int64 {
	if math.IsNaN(sec) || math.IsInf(sec, 0) || sec <= 0 {
		return 0
	}
	return int64(math.Round(sec * 1000))
}

func clampConfidence(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
