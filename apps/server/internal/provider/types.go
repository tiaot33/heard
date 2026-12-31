package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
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

type UsageMetadata struct {
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	AudioDurationMs  int64  `json:"audio_duration_ms,omitzero"`
	InputTokens      int64  `json:"input_tokens,omitzero"`
	AudioInputTokens int64  `json:"audio_input_tokens,omitzero"`
	OutputTokens     int64  `json:"output_tokens,omitzero"`
	ReasoningTokens  int64  `json:"reasoning_tokens,omitzero"`
	CachedTokens     int64  `json:"cached_tokens,omitzero"`
	LatencyMs        int64  `json:"latency_ms,omitzero"`
}

type ProviderIdentity interface {
	ProviderName() string
	ModelName() string
}

type ASRResult struct {
	Segments []ASRSegment
	Usage    UsageMetadata
}

type ASRProvider interface {
	Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error)
}

type ASRProviderWithUsage interface {
	TranscribeWithUsage(ctx context.Context, req ASRRequest) (ASRResult, error)
}

// TranscribeWithUsage invokes TranscribeWithUsage when supported by p, or falls
// back to Transcribe while still measuring wall-clock latency for legacy mocks.
func TranscribeWithUsage(ctx context.Context, p ASRProvider, req ASRRequest) (ASRResult, error) {
	if p == nil {
		return ASRResult{}, errors.New("ASR provider is nil")
	}
	if withUsage, ok := p.(ASRProviderWithUsage); ok {
		return withUsage.TranscribeWithUsage(ctx, req)
	}
	start := time.Now()
	segs, err := p.Transcribe(ctx, req)
	usage := UsageMetadata{LatencyMs: time.Since(start).Milliseconds()}
	if id, ok := p.(ProviderIdentity); ok {
		usage.Provider = id.ProviderName()
		usage.Model = id.ModelName()
	}
	if err != nil {
		return ASRResult{Usage: usage}, err
	}
	return ASRResult{Segments: segs, Usage: usage}, nil
}

// ClassifyUsageError maps a provider error to a normalized usage ledger status
// ("ok" | "error" | "rate_limited" | "timeout") and compact error_code.
func ClassifyUsageError(err error) (status, errorCode string) {
	if err == nil {
		return "ok", ""
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		code := fmt.Sprintf("http_%d", apiErr.StatusCode)
		switch apiErr.StatusCode {
		case http.StatusTooManyRequests:
			return "rate_limited", code
		case http.StatusRequestTimeout, http.StatusGatewayTimeout:
			return "timeout", code
		default:
			return "error", code
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", "deadline_exceeded"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout", "network_timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "error", "canceled"
	}
	return "error", "provider_error"
}

type openAIUsageRaw struct {
	Type                 string  `json:"type"`
	Seconds              float64 `json:"seconds"`
	PromptTokens         int64   `json:"prompt_tokens"`
	InputTokens          int64   `json:"input_tokens"`
	CompletionTokens     int64   `json:"completion_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	TotalTokens          int64   `json:"total_tokens"`
	PromptCacheHitTokens int64   `json:"prompt_cache_hit_tokens"`
	CacheReadInputTokens int64   `json:"cache_read_input_tokens"`
	PromptTokensDetails  *struct {
		CachedTokens int64 `json:"cached_tokens"`
		AudioTokens  int64 `json:"audio_tokens"`
		TextTokens   int64 `json:"text_tokens"`
	} `json:"prompt_tokens_details"`
	InputTokenDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
		AudioTokens  int64 `json:"audio_tokens"`
		TextTokens   int64 `json:"text_tokens"`
	} `json:"input_token_details"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
		AudioTokens  int64 `json:"audio_tokens"`
		TextTokens   int64 `json:"text_tokens"`
	} `json:"input_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func extractOpenAIUsage(raw *openAIUsageRaw) UsageMetadata {
	if raw == nil {
		return UsageMetadata{}
	}
	prompt := max(int64(0), cmp.Or(raw.PromptTokens, raw.InputTokens))
	completion := max(int64(0), cmp.Or(raw.CompletionTokens, raw.OutputTokens))

	var audioIn, cached, explicitText, reasoning int64
	cached = max(cached, max(int64(0), raw.PromptCacheHitTokens), max(int64(0), raw.CacheReadInputTokens))
	if d := raw.PromptTokensDetails; d != nil {
		audioIn = max(audioIn, d.AudioTokens)
		cached = max(cached, d.CachedTokens)
		explicitText = max(explicitText, d.TextTokens)
	}
	if d := raw.InputTokenDetails; d != nil {
		audioIn = max(audioIn, d.AudioTokens)
		cached = max(cached, d.CachedTokens)
		explicitText = max(explicitText, d.TextTokens)
	}
	if d := raw.InputTokensDetails; d != nil {
		audioIn = max(audioIn, d.AudioTokens)
		cached = max(cached, d.CachedTokens)
		explicitText = max(explicitText, d.TextTokens)
	}
	if d := raw.CompletionTokensDetails; d != nil {
		reasoning = max(reasoning, d.ReasoningTokens)
	}
	if d := raw.OutputTokensDetails; d != nil {
		reasoning = max(reasoning, d.ReasoningTokens)
	}

	textIn := explicitText
	if textIn == 0 {
		if prompt > 0 {
			textIn = max(int64(0), prompt-audioIn)
		} else if raw.TotalTokens > 0 {
			textIn = max(int64(0), raw.TotalTokens-completion-audioIn)
		}
	}

	output := completion
	if reasoning > 0 && completion >= reasoning {
		output = completion - reasoning
	}

	var audioDurMs int64
	if raw.Seconds > 0 {
		audioDurMs = secondsToMs(raw.Seconds)
	}

	return UsageMetadata{
		AudioDurationMs:  audioDurMs,
		InputTokens:      textIn,
		AudioInputTokens: audioIn,
		OutputTokens:     output,
		ReasoningTokens:  reasoning,
		CachedTokens:     cached,
	}
}

type EmbeddingResult struct {
	Model   string
	Dim     int
	Vectors [][]float32
	Usage   UsageMetadata
}

type EmbeddingProvider interface {
	Embed(ctx context.Context, texts []string) (EmbeddingResult, error)
}

// EmbeddingModelName returns the configured model identifier for emb when the
// provider exposes ModelName() string or Model() string, or "" otherwise.
func EmbeddingModelName(emb EmbeddingProvider) string {
	if emb == nil {
		return ""
	}
	if named, ok := emb.(interface{ ModelName() string }); ok {
		return strings.TrimSpace(named.ModelName())
	}
	if named, ok := emb.(interface{ Model() string }); ok {
		return strings.TrimSpace(named.Model())
	}
	return ""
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
	Usage           UsageMetadata `json:"-"`
}

type LLMProvider interface {
	Summarize(ctx context.Context, req SummarizeRequest) (SummarizeResult, error)
}

type CorrectionLine struct {
	Seq     int    `json:"seq"`
	Speaker string `json:"speaker"`
	Text    string `json:"text"`
	StartMs int64  `json:"start_ms,omitzero"`
	EndMs   int64  `json:"end_ms,omitzero"`
	Channel string `json:"channel,omitempty"`
}

type GlossaryEntry struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type CorrectTranscriptRequest struct {
	SessionTitle       string
	SourceType         string
	SourceApp          string
	Tags               []string
	Speakers           []string
	Hotwords           []string
	SessionGlossary    []GlossaryEntry
	ContextBefore      []CorrectionLine
	Window             []CorrectionLine
	ContextAfter       []CorrectionLine
	AudioData          []byte
	AudioFormat        string
	AudioWindowStartMs int64
	AudioWindowEndMs   int64
	DualTrack          bool
}

type CorrectionEdit struct {
	Seq  int    `json:"seq"`
	From string `json:"from"`
	To   string `json:"to"`
}

const (
	AudioRefinementActionRewrite = "rewrite"
	AudioRefinementActionSplit   = "split"
	AudioRefinementActionDrop    = "drop"
)

type AudioRefinementSplitSegment struct {
	Speaker     string `json:"speaker"`
	Text        string `json:"text"`
	SplitAnchor string `json:"split_anchor,omitempty"`
}

type AudioRefinementOp struct {
	Seq      int                           `json:"seq"`
	Action   string                        `json:"action"`
	Text     string                        `json:"text,omitempty"`
	Speaker  string                        `json:"speaker,omitempty"`
	Segments []AudioRefinementSplitSegment `json:"segments,omitempty"`
	Reason   string                        `json:"reason,omitempty"`
}

type CorrectTranscriptResult struct {
	Edits []CorrectionEdit    `json:"edits"`
	Ops   []AudioRefinementOp `json:"ops,omitempty"`
	Usage UsageMetadata       `json:"-"`
}

type TranscriptCorrector interface {
	CorrectTranscript(ctx context.Context, req CorrectTranscriptRequest) (CorrectTranscriptResult, error)
}

type DigestSessionInput struct {
	SessionID      string   `json:"session_id"`
	Title          string   `json:"title"`
	Kind           string   `json:"kind"`
	StartedAt      string   `json:"started_at"`
	DurationMs     int64    `json:"duration_ms"`
	SourceType     string   `json:"source_type,omitempty"`
	SourceApp      string   `json:"source_app,omitempty"`
	Summary        string   `json:"summary"`
	KeyConclusions []string `json:"key_conclusions,omitempty"`
	Speakers       []string `json:"speakers,omitempty"`
	Tags           []string `json:"tags,omitempty"`
}

type DigestRequest struct {
	PeriodType string
	PeriodKey  string
	From       string
	To         string
	Timezone   string
	Sessions   []DigestSessionInput
}

type DigestItem struct {
	Text       string   `json:"text"`
	SessionIDs []string `json:"session_ids"`
}

type DigestResult struct {
	Overview        string        `json:"overview"`
	MainConclusions []DigestItem  `json:"main_conclusions"`
	FollowUps       []DigestItem  `json:"follow_ups"`
	VoiceNotes      []DigestItem  `json:"voice_notes"`
	Usage           UsageMetadata `json:"-"`
}

type DigestProvider interface {
	GenerateDigest(ctx context.Context, req DigestRequest) (DigestResult, error)
}

type RelistenContextLine struct {
	Seq     int    `json:"seq"`
	Speaker string `json:"speaker"`
	StartMs int64  `json:"start_ms"`
	EndMs   int64  `json:"end_ms"`
	Text    string `json:"text"`
}

type RelistenRequest struct {
	SessionTitle  string
	SourceType    string
	SourceApp     string
	StartedAt     string
	StartMs       int64
	EndMs         int64
	Question      string
	ContextBefore []RelistenContextLine
	ExcerptLines  []RelistenContextLine
	ContextAfter  []RelistenContextLine
	AudioData     []byte
	AudioFormat   string
}

type RelistenResult struct {
	ExcerptTranscript string        `json:"excerpt_transcript"`
	Answer            string        `json:"answer"`
	Confidence        string        `json:"confidence"`
	Notes             string        `json:"notes,omitempty"`
	Usage             UsageMetadata `json:"-"`
}

type AudioRelistener interface {
	RelistenAudio(ctx context.Context, req RelistenRequest) (RelistenResult, error)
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
