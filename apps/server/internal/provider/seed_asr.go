package provider

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	DefaultSeedASRBaseURL    = "https://openspeech.bytedance.com/api/v3/auc/bigmodel"
	DefaultSeedASRResourceID = "volc.seedasr.auc"
	DefaultSeedASRTimeout    = 10 * time.Minute

	// SeedASRMaxRawAudioBytes keeps the Base64-encoded JSON payload (~80 MiB)
	// safely below Volcano Engine's 100 MiB gateway ceiling.
	SeedASRMaxRawAudioBytes = 60 << 20

	// SeedASRMaxWindowDuration is a conservative margin under Volcano Engine's
	// 4-hour single-task hard limit so whole Episodes stay in one call unless
	// a recording truly exceeds the upstream ceiling.
	SeedASRMaxWindowDuration = 230 * time.Minute

	defaultSeedPollInterval    = 1 * time.Second
	defaultSeedMaxPollInterval = 5 * time.Second
	defaultSeedMaxRetries      = 2
	defaultSeedRequestTimeout  = 2 * time.Minute

	maxSeedHotwordCount   = 200
	maxSeedContextRunes   = 4000
	maxSeedFFmpegErrBytes = 8 << 10
)

type SeedASRConfig struct {
	BaseURL         string
	APIKey          string
	AppKey          string
	AccessKey       string
	ResourceID      string
	Timeout         time.Duration
	FFmpegBin       string
	MaxRawBytes     int64
	PollInterval    time.Duration
	MaxPollInterval time.Duration
	// MaxRetries controls bounded retries on transient 429/5xx/55xxxxxx errors.
	// 0 uses defaultSeedMaxRetries (2); negative disables retries.
	MaxRetries int
	HTTPClient *http.Client
}

type SeedASR struct {
	submitURL       string
	queryURL        string
	apiKey          string
	appKey          string
	accessKey       string
	resourceID      string
	timeout         time.Duration
	ffmpegBin       string
	maxRawBytes     int64
	pollInterval    time.Duration
	maxPollInterval time.Duration
	maxRetries      int
	client          *http.Client
}

func NewSeedASR(cfg SeedASRConfig) (*SeedASR, error) {
	baseRaw := cmp.Or(strings.TrimSpace(cfg.BaseURL), DefaultSeedASRBaseURL)
	baseRaw = strings.TrimRight(baseRaw, "/")
	for _, tail := range []string{"/submit", "/query", "/recognize/flash"} {
		if trimmed, ok := strings.CutSuffix(baseRaw, tail); ok && trimmed != "" {
			baseRaw = trimmed
			break
		}
	}

	submitURL, err := buildEndpointURL(baseRaw, "/submit")
	if err != nil {
		return nil, fmt.Errorf("seed_asr %w", err)
	}
	queryURL, err := buildEndpointURL(baseRaw, "/query")
	if err != nil {
		return nil, fmt.Errorf("seed_asr %w", err)
	}

	apiKey := strings.TrimSpace(cfg.APIKey)
	appKey := strings.TrimSpace(cfg.AppKey)
	accessKey := strings.TrimSpace(cfg.AccessKey)
	if apiKey == "" && (appKey == "" || accessKey == "") {
		return nil, errors.New("seed_asr API key is required")
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("seed_asr timeout must be >= 0")
	}

	timeout := cmp.Or(cfg.Timeout, DefaultSeedASRTimeout)
	maxRawBytes := cfg.MaxRawBytes
	if maxRawBytes <= 0 {
		maxRawBytes = SeedASRMaxRawAudioBytes
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultSeedPollInterval
	}
	maxPollInterval := cfg.MaxPollInterval
	if maxPollInterval <= 0 {
		maxPollInterval = max(defaultSeedMaxPollInterval, pollInterval)
	}
	if maxPollInterval < pollInterval {
		maxPollInterval = pollInterval
	}
	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = defaultSeedMaxRetries
	} else if maxRetries < 0 {
		maxRetries = 0
	}

	var client *http.Client
	if cfg.HTTPClient != nil {
		// Shallow-copy caller's client so we never mutate it while enforcing a
		// strict no-redirect guard that protects custom secret headers (X-Api-Key /
		// X-Api-Access-Key) and prevents replaying large Base64 audio bodies.
		copied := *cfg.HTTPClient
		copied.CheckRedirect = blockSeedRedirects
		client = &copied
	} else {
		// Individual HTTP calls are bounded by per-request context timeouts and
		// the overall job deadline, so the client itself should not impose a
		// shorter timeout than a large Base64 upload.
		client = &http.Client{
			Timeout:       max(defaultSeedRequestTimeout, timeout),
			CheckRedirect: blockSeedRedirects,
		}
	}

	return &SeedASR{
		submitURL:       submitURL.String(),
		queryURL:        queryURL.String(),
		apiKey:          apiKey,
		appKey:          appKey,
		accessKey:       accessKey,
		resourceID:      cmp.Or(strings.TrimSpace(cfg.ResourceID), DefaultSeedASRResourceID),
		timeout:         timeout,
		ffmpegBin:       cmp.Or(strings.TrimSpace(cfg.FFmpegBin), "ffmpeg"),
		maxRawBytes:     maxRawBytes,
		pollInterval:    pollInterval,
		maxPollInterval: maxPollInterval,
		maxRetries:      maxRetries,
		client:          client,
	}, nil
}

type seedCorpus struct {
	Context string `json:"context,omitempty"`
}

type seedRequestOptions struct {
	ModelName         string      `json:"model_name"`
	EnableITN         bool        `json:"enable_itn"`
	EnablePunc        bool        `json:"enable_punc"`
	EnableSpeakerInfo bool        `json:"enable_speaker_info"`
	ShowUtterances    bool        `json:"show_utterances"`
	Corpus            *seedCorpus `json:"corpus,omitempty"`
}

type seedHotwordItem struct {
	Word string `json:"word"`
}

type seedDialogCtxItem struct {
	Text string `json:"text"`
}

type seedCorpusContext struct {
	Hotwords    []seedHotwordItem   `json:"hotwords,omitempty"`
	ContextType string              `json:"context_type,omitempty"`
	ContextData []seedDialogCtxItem `json:"context_data,omitempty"`
}

type seedHeaderError struct {
	ReqID   string `json:"reqid"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type seedWordRaw struct {
	Text       string  `json:"text"`
	StartTime  int64   `json:"start_time"`
	EndTime    int64   `json:"end_time"`
	Confidence float64 `json:"confidence"`
}

type seedUtteranceAdditions struct {
	Speaker string `json:"speaker"`
}

type seedUtteranceRaw struct {
	Text      string                  `json:"text"`
	StartTime int64                   `json:"start_time"`
	EndTime   int64                   `json:"end_time"`
	Additions *seedUtteranceAdditions `json:"additions"`
	Words     []seedWordRaw           `json:"words"`
}

type seedQueryResponse struct {
	Header    *seedHeaderError `json:"header"`
	AudioInfo struct {
		Duration int64 `json:"duration"`
	} `json:"audio_info"`
	Result *struct {
		Text       string             `json:"text"`
		Utterances []seedUtteranceRaw `json:"utterances"`
	} `json:"result"`
}

func (c *SeedASR) ProviderName() string {
	return "seed_asr"
}

func (c *SeedASR) ModelName() string {
	return c.resourceID
}

func (c *SeedASR) Transcribe(ctx context.Context, req ASRRequest) ([]ASRSegment, error) {
	res, err := c.TranscribeWithUsage(ctx, req)
	if err != nil {
		return nil, err
	}
	return res.Segments, nil
}

func (c *SeedASR) TranscribeWithUsage(ctx context.Context, req ASRRequest) (ASRResult, error) {
	start := time.Now()
	usage := UsageMetadata{
		Provider: "seed_asr",
		Model:    c.resourceID,
	}
	if strings.TrimSpace(req.AudioPath) == "" {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, errors.New("audio path is required")
	}

	jobCtx := ctx
	var cancel context.CancelFunc
	if c.timeout > 0 {
		jobCtx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}

	audioPath, cleanup, err := c.prepareAudio(jobCtx, req.AudioPath)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, err
	}
	defer cleanup()

	payload, err := buildSeedSubmitPayload(audioPath, req)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, err
	}

	outcome, err := c.submitWithRetry(jobCtx, payload, req.Diarize)
	if err != nil {
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Usage: usage}, err
	}
	if outcome.done {
		usage.AudioDurationMs = outcome.audioDurationMs
		usage.LatencyMs = time.Since(start).Milliseconds()
		return ASRResult{Segments: outcome.segments, Usage: usage}, nil
	}

	segs, durMs, err := c.pollResult(jobCtx, outcome.reqID, req.Diarize)
	usage.AudioDurationMs = durMs
	usage.LatencyMs = time.Since(start).Milliseconds()
	if err != nil {
		return ASRResult{Usage: usage}, err
	}
	return ASRResult{Segments: segs, Usage: usage}, nil
}

// ProbeAuth verifies Seed-ASR 2.0 connectivity, API key authentication, and resource
// entitlement by querying a fresh non-existent request ID on /query (never invokes
// /submit and therefore never creates a billable transcription task).
func (c *SeedASR) ProbeAuth(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	reqID := newUUIDv4()
	httpStatus, apiCode, apiMsg, retryAfter, rawBody, err := c.doRequest(probeCtx, c.queryURL, reqID, []byte("{}"))
	if err != nil {
		return err
	}
	// Always fail on explicit HTTP or Volcano auth/entitlement errors first.
	if httpStatus == http.StatusUnauthorized || httpStatus == http.StatusForbidden ||
		apiCode == "45000010" || apiCode == "45000030" {
		return c.seedStatusToAPIError(httpStatus, apiCode, apiMsg, retryAfter, rawBody)
	}
	if httpStatus >= 200 && httpStatus < 300 {
		switch apiCode {
		case "20000000", "20000001", "20000002", "20000003":
			return nil
		}
		if (apiCode == "45000001" || apiCode == "45000000") && isSeedTaskNotFound(http.StatusOK, apiCode, apiMsg) {
			return nil
		}
	}
	// Require a verified Volcano task-not-found status code & message on 404; never treat
	// arbitrary HTTP 404 responses (e.g. wrong base_url or proxy path) as authenticated.
	if httpStatus == http.StatusNotFound && (apiCode == "45000001" || apiCode == "45000000") && isSeedTaskNotFound(http.StatusOK, apiCode, apiMsg) {
		return nil
	}
	return c.seedStatusToAPIError(httpStatus, apiCode, apiMsg, retryAfter, rawBody)
}

func isSeedNativeCompressedAudio(audioPath string) bool {
	switch strings.ToLower(filepath.Ext(audioPath)) {
	case ".ogg", ".opus", ".mp3", ".m4a":
		return true
	default:
		return false
	}
}

func (c *SeedASR) prepareAudio(ctx context.Context, audioPath string) (string, func(), error) {
	noop := func() {}
	info, err := os.Stat(audioPath)
	if err != nil {
		return "", noop, fmt.Errorf("stat audio file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", noop, fmt.Errorf("audio path %q is not a regular file", audioPath)
	}
	if info.Size() <= 0 {
		return "", noop, &APIError{
			Provider:   "seed_asr",
			StatusCode: http.StatusBadRequest,
			Body:       "audio file is empty",
		}
	}

	if isSeedNativeCompressedAudio(audioPath) && info.Size() <= c.maxRawBytes {
		return audioPath, noop, nil
	}

	tmpFile, err := os.CreateTemp("", "heard-seed-asr-*.ogg")
	if err != nil {
		return "", noop, fmt.Errorf("create seed_asr temp ogg: %w", err)
	}
	tmpPath := tmpFile.Name()
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return "", noop, fmt.Errorf("close seed_asr temp ogg: %w", err)
	}
	cleanup := func() { _ = os.Remove(tmpPath) }

	// 16kHz mono 32kbps VBR Ogg Opus (BSD-3-Clause libopus) keeps speech crisp for ASR
	// while fitting a full 230-minute window under SeedASRMaxRawAudioBytes (60 MiB).
	args := []string{
		"-hide_banner",
		"-loglevel", "error",
		"-nostdin",
		"-y",
		"-i", audioPath,
		"-vn",
		"-ac", "1",
		"-ar", "16000",
		"-c:a", "libopus",
		"-b:a", "32k",
		"-vbr", "on",
		"-application", "audio",
		"-f", "ogg",
		tmpPath,
	}
	cmd := exec.CommandContext(ctx, c.ffmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &limitedErrWriter{buf: &stderr, limit: maxSeedFFmpegErrBytes}
	if err := cmd.Run(); err != nil {
		cleanup()
		if ctx.Err() != nil {
			return "", noop, context.Cause(ctx)
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", noop, fmt.Errorf("seed_asr ffmpeg ogg opus transcode failed: %w: %s", err, msg)
		}
		return "", noop, fmt.Errorf("seed_asr ffmpeg ogg opus transcode failed: %w", err)
	}

	outInfo, err := os.Stat(tmpPath)
	if err != nil {
		cleanup()
		return "", noop, fmt.Errorf("stat transcoded seed_asr ogg: %w", err)
	}
	if outInfo.Size() <= 0 {
		cleanup()
		return "", noop, errors.New("seed_asr ffmpeg produced empty ogg")
	}
	if outInfo.Size() > c.maxRawBytes {
		cleanup()
		return "", noop, &APIError{
			Provider:   "seed_asr",
			StatusCode: http.StatusRequestEntityTooLarge,
			Body:       fmt.Sprintf("compressed audio size %d bytes exceeds seed_asr payload budget of %d bytes", outInfo.Size(), c.maxRawBytes),
		}
	}
	return tmpPath, cleanup, nil
}

type limitedErrWriter struct {
	buf   *bytes.Buffer
	limit int
}

func (w *limitedErrWriter) Write(p []byte) (int, error) {
	if rem := w.limit - w.buf.Len(); rem > 0 {
		if len(p) > rem {
			_, _ = w.buf.Write(p[:rem])
		} else {
			_, _ = w.buf.Write(p)
		}
	}
	return len(p), nil
}

func buildSeedCorpusContext(prompt string, hotwords []string) string {
	var ctxObj seedCorpusContext
	usedRunes := 0

	trimmedPrompt := strings.TrimSpace(prompt)
	if trimmedPrompt != "" {
		promptRunes := []rune(trimmedPrompt)
		maxPromptRunes := maxSeedContextRunes / 2
		if len(promptRunes) > maxPromptRunes {
			trimmedPrompt = string(promptRunes[:maxPromptRunes])
			usedRunes = maxPromptRunes
		} else {
			usedRunes = len(promptRunes)
		}
		ctxObj.ContextType = "dialog_ctx"
		ctxObj.ContextData = []seedDialogCtxItem{{Text: trimmedPrompt}}
	}

	terms := dedupeTrimmedHotwords(hotwords)
	if len(terms) > 0 {
		items := make([]seedHotwordItem, 0, min(len(terms), maxSeedHotwordCount))
		for _, term := range terms {
			if len(items) >= maxSeedHotwordCount {
				break
			}
			rCount := utf8.RuneCountInString(term)
			if usedRunes+rCount > maxSeedContextRunes {
				break
			}
			items = append(items, seedHotwordItem{Word: term})
			usedRunes += rCount
		}
		if len(items) > 0 {
			ctxObj.Hotwords = items
		}
	}

	if len(ctxObj.Hotwords) == 0 && len(ctxObj.ContextData) == 0 {
		return ""
	}
	b, err := json.Marshal(ctxObj)
	if err != nil {
		return ""
	}
	return string(b)
}

// normalizeSeedLanguage maps req.Language into Volcano Engine's optional
// audio.language field. Empty, "auto", and bare "zh" (heard's default) are
// omitted so Seed-ASR 2.0 keeps its native Chinese+English+dialect mode;
// explicit locales such as "ja-JP", "de-DE", "en-US", or "zh-CN" are forwarded.
func normalizeSeedLanguage(lang string) string {
	trimmed := strings.TrimSpace(lang)
	switch strings.ToLower(trimmed) {
	case "", "auto", "zh":
		return ""
	default:
		return trimmed
	}
}

func buildSeedSubmitPayload(audioPath string, req ASRRequest) ([]byte, error) {
	f, err := os.Open(audioPath)
	if err != nil {
		return nil, fmt.Errorf("open audio file: %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat audio file: %w", err)
	}

	reqOpts := seedRequestOptions{
		ModelName:         "bigmodel",
		EnableITN:         true,
		EnablePunc:        true,
		EnableSpeakerInfo: req.Diarize,
		ShowUtterances:    true,
	}
	if ctxJSON := buildSeedCorpusContext(req.Prompt, req.Hotwords); ctxJSON != "" {
		reqOpts.Corpus = &seedCorpus{Context: ctxJSON}
	}
	reqOptsJSON, err := json.Marshal(reqOpts)
	if err != nil {
		return nil, fmt.Errorf("marshal seed_asr request options: %w", err)
	}

	mid := `"},"request":`
	if audioLang := normalizeSeedLanguage(req.Language); audioLang != "" {
		langJSON, err := json.Marshal(audioLang)
		if err != nil {
			return nil, fmt.Errorf("marshal seed_asr language: %w", err)
		}
		mid = `","language":` + string(langJSON) + `},"request":`
	}

	// Pre-size buffer to stream Base64 directly without duplicating large audio slices.
	const prefix = `{"user":{"uid":"heard"},"audio":{"data":"`
	const suffix = `}`
	b64Len := base64.StdEncoding.EncodedLen(int(info.Size()))
	var buf bytes.Buffer
	buf.Grow(len(prefix) + b64Len + len(mid) + len(reqOptsJSON) + len(suffix))
	buf.WriteString(prefix)

	enc := base64.NewEncoder(base64.StdEncoding, &buf)
	if _, err := io.Copy(enc, f); err != nil {
		return nil, fmt.Errorf("base64 encode audio file: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize base64 audio encoding: %w", err)
	}

	buf.WriteString(mid)
	buf.Write(reqOptsJSON)
	buf.WriteString(suffix)
	return buf.Bytes(), nil
}

func blockSeedRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *SeedASR) setHeaders(h http.Header, reqID string) {
	h.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		h.Set("X-Api-Key", c.apiKey)
	} else {
		h.Set("X-Api-App-Key", c.appKey)
		h.Set("X-Api-Access-Key", c.accessKey)
	}
	h.Set("X-Api-Resource-Id", c.resourceID)
	h.Set("X-Api-Request-Id", reqID)
	h.Set("X-Api-Sequence", "-1")
}

func (c *SeedASR) doRequest(ctx context.Context, endpoint, reqID string, bodyBytes []byte) (int, string, string, time.Duration, []byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return 0, "", "", 0, nil, fmt.Errorf("build seed_asr request: %w", redactTransportError(err))
	}
	c.setHeaders(httpReq.Header, reqID)

	resp, err := c.client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", "", 0, nil, context.Cause(ctx)
		}
		return 0, "", "", 0, nil, fmt.Errorf("seed_asr request failed: %w", redactTransportError(err))
	}
	defer resp.Body.Close()

	retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"))
	apiCode := strings.TrimSpace(resp.Header.Get("X-Api-Status-Code"))
	apiMsg := strings.TrimSpace(resp.Header.Get("X-Api-Message"))

	rawBody, err := readBoundedBody(resp.Body)
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", "", 0, nil, context.Cause(ctx)
		}
		return 0, "", "", 0, nil, fmt.Errorf("read seed_asr response: %w", err)
	}

	// Fallback to JSON header.code / header.message when response headers omit X-Api-Status-Code
	// (e.g. gateway HTTP 400 validation rejections).
	if (apiCode == "" || apiMsg == "") && isJSONObject(rawBody) {
		var hdrWrap struct {
			Header *seedHeaderError `json:"header"`
		}
		if json.Unmarshal(rawBody, &hdrWrap) == nil && hdrWrap.Header != nil {
			if apiCode == "" && hdrWrap.Header.Code != 0 {
				apiCode = strconv.Itoa(hdrWrap.Header.Code)
			}
			if apiMsg == "" && strings.TrimSpace(hdrWrap.Header.Message) != "" {
				apiMsg = strings.TrimSpace(hdrWrap.Header.Message)
			}
		}
	}

	return resp.StatusCode, apiCode, apiMsg, retryAfter, rawBody, nil
}

func (c *SeedASR) sanitizeSecret(s string) string {
	if s == "" {
		return s
	}
	if c.apiKey != "" {
		s = strings.ReplaceAll(s, c.apiKey, "[REDACTED]")
	}
	if c.accessKey != "" {
		s = strings.ReplaceAll(s, c.accessKey, "[REDACTED]")
	}
	return s
}

func (c *SeedASR) seedStatusToAPIError(httpStatus int, apiCode, apiMsg string, retryAfter time.Duration, rawBody []byte) *APIError {
	if httpStatus >= 300 && httpStatus < 400 {
		return &APIError{
			Provider:   "seed_asr",
			StatusCode: httpStatus,
			Body:       "unexpected HTTP redirect blocked",
		}
	}

	mappedStatus := httpStatus
	switch {
	case apiCode == "45000010":
		mappedStatus = http.StatusUnauthorized
	case apiCode == "45000030":
		mappedStatus = http.StatusForbidden
	case strings.HasPrefix(apiCode, "45") || (strings.HasPrefix(apiCode, "4") && apiCode != "408" && apiCode != "429"):
		if httpStatus < 400 || httpStatus >= 500 || httpStatus == http.StatusRequestTimeout || httpStatus == http.StatusTooManyRequests {
			mappedStatus = http.StatusBadRequest
		}
	case apiCode == "55000031":
		mappedStatus = http.StatusServiceUnavailable
	case strings.HasPrefix(apiCode, "55") || strings.HasPrefix(apiCode, "5"):
		if httpStatus < 500 {
			mappedStatus = http.StatusBadGateway
		}
	case httpStatus >= 200 && httpStatus < 300:
		// Unexpected non-20000000 status code on HTTP 200: treat unknown 5xx/other as transient 502.
		mappedStatus = http.StatusBadGateway
	}

	var parts []string
	if apiCode != "" {
		parts = append(parts, "status_code="+apiCode)
	}
	if apiMsg != "" {
		parts = append(parts, apiMsg)
	} else if len(rawBody) > 0 {
		bodySnippet := strings.TrimSpace(readErrorBody(bytes.NewReader(rawBody)))
		if bodySnippet != "" && bodySnippet != "{}" {
			parts = append(parts, bodySnippet)
		}
	}

	return &APIError{
		Provider:   "seed_asr",
		StatusCode: mappedStatus,
		Body:       c.sanitizeSecret(strings.Join(parts, ": ")),
		RetryAfter: retryAfter,
	}
}

func isRetryableSeedErr(err error) (bool, time.Duration) {
	if err == nil {
		return false, 0
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, 0
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.IsRetryable(), apiErr.RetryAfter
	}
	// Transport / I/O errors while ctx is still live are retryable.
	return true, 0
}

type seedSubmitOutcome struct {
	reqID           string
	done            bool
	segments        []ASRSegment
	audioDurationMs int64
}

type seedQueryProbeResult int

const (
	seedProbeUnknown seedQueryProbeResult = iota
	seedProbeNotFound
	seedProbeAccepted
	seedProbeDone
	seedProbePermanentErr
)

// isAmbiguousSubmitFailure reports whether a retryable /submit failure might
// have already created a billable task on the server. Default-safe: every
// retryable failure except explicit 429 rate-limit or 55000031 server-busy
// rejections is treated as ambiguous so /query is always probed first.
func isAmbiguousSubmitFailure(doErr error, httpStatus int, apiCode string) bool {
	if doErr != nil {
		return true
	}
	// Explicit 429 rate-limit or 55000031 server-busy rejections did not accept the task.
	if httpStatus == http.StatusTooManyRequests || apiCode == "55000031" {
		return false
	}
	return true
}

func isSeedTaskNotFound(httpStatus int, apiCode, apiMsg string) bool {
	if httpStatus == http.StatusNotFound {
		return true
	}
	if apiCode != "45000001" && apiCode != "45000000" {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(apiMsg))
	return strings.Contains(lower, "not found") ||
		strings.Contains(lower, "not exist") ||
		strings.Contains(lower, "non-existent") ||
		strings.Contains(lower, "no such") ||
		strings.Contains(lower, "unknown task") ||
		strings.Contains(lower, "invalid request id")
}

func (c *SeedASR) probeSubmittedTask(ctx context.Context, reqID string, diarize bool) (seedQueryProbeResult, []ASRSegment, int64, error) {
	httpStatus, apiCode, apiMsg, retryAfter, rawBody, err := c.doRequest(ctx, c.queryURL, reqID, []byte("{}"))
	if err != nil {
		return seedProbeUnknown, nil, 0, nil
	}
	if httpStatus >= 200 && httpStatus < 300 {
		switch apiCode {
		case "20000000":
			segs, durMs, parseErr := parseSeedQueryResponseWithDuration(rawBody, diarize)
			return seedProbeDone, segs, durMs, parseErr
		case "20000003":
			return seedProbeDone, []ASRSegment{}, 0, nil
		case "20000001", "20000002":
			return seedProbeAccepted, nil, 0, nil
		}
	}
	if isSeedTaskNotFound(httpStatus, apiCode, apiMsg) {
		return seedProbeNotFound, nil, 0, nil
	}
	apiErr := c.seedStatusToAPIError(httpStatus, apiCode, apiMsg, retryAfter, rawBody)
	if !apiErr.IsRetryable() {
		return seedProbePermanentErr, nil, 0, apiErr
	}
	return seedProbeUnknown, nil, 0, nil
}

func (c *SeedASR) submitWithRetry(ctx context.Context, payload []byte, diarize bool) (seedSubmitOutcome, error) {
	var lastErr error
	delay := c.pollInterval
	reqID := newUUIDv4()

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if ctx.Err() != nil {
			return seedSubmitOutcome{}, context.Cause(ctx)
		}
		httpStatus, apiCode, apiMsg, retryAfter, rawBody, doErr := c.doRequest(ctx, c.submitURL, reqID, payload)
		err := doErr
		if err == nil {
			if httpStatus >= 200 && httpStatus < 300 {
				switch apiCode {
				case "20000000", "20000001", "20000002":
					return seedSubmitOutcome{reqID: reqID}, nil
				case "20000003":
					return seedSubmitOutcome{reqID: reqID, done: true, segments: []ASRSegment{}}, nil
				}
			}
			err = c.seedStatusToAPIError(httpStatus, apiCode, apiMsg, retryAfter, rawBody)
		}
		lastErr = err
		retryable, errRetryAfter := isRetryableSeedErr(err)
		if !retryable {
			return seedSubmitOutcome{}, lastErr
		}

		wait := delay
		if errRetryAfter > wait {
			wait = min(errRetryAfter, c.maxPollInterval)
		}

		// When /submit fails ambiguously (disconnect, truncated body, 5xx/timeout),
		// keep probing /query with the SAME X-Api-Request-Id until the server confirms
		// accepted/done/not-found/permanent or ctx expires — NEVER re-enter /submit
		// while acceptance is unknown (prevents duplicate billing and ID collision).
		if isAmbiguousSubmitFailure(doErr, httpStatus, apiCode) {
			probeWait := wait
			confirmedNotFound := false
			for !confirmedNotFound {
				if sleepErr := sleepWithContext(ctx, probeWait); sleepErr != nil {
					return seedSubmitOutcome{}, sleepErr
				}
				probeState, segs, durMs, probeErr := c.probeSubmittedTask(ctx, reqID, diarize)
				if ctx.Err() != nil {
					return seedSubmitOutcome{}, context.Cause(ctx)
				}
				switch probeState {
				case seedProbeDone:
					return seedSubmitOutcome{reqID: reqID, done: true, segments: segs, audioDurationMs: durMs}, probeErr
				case seedProbeAccepted:
					return seedSubmitOutcome{reqID: reqID}, nil
				case seedProbePermanentErr:
					return seedSubmitOutcome{}, probeErr
				case seedProbeNotFound:
					confirmedNotFound = true
				case seedProbeUnknown:
					probeWait = nextPollDelay(probeWait, c.maxPollInterval)
				}
			}
			if attempt == c.maxRetries {
				return seedSubmitOutcome{}, lastErr
			}
			// Confirmed never accepted: safe to allocate a fresh request ID.
			reqID = newUUIDv4()
			delay = min(delay*2, c.maxPollInterval)
			continue
		}

		if attempt == c.maxRetries {
			return seedSubmitOutcome{}, lastErr
		}
		if sleepErr := sleepWithContext(ctx, wait); sleepErr != nil {
			return seedSubmitOutcome{}, sleepErr
		}
		reqID = newUUIDv4()
		delay = min(delay*2, c.maxPollInterval)
	}
	return seedSubmitOutcome{}, lastErr
}

func (c *SeedASR) pollResult(ctx context.Context, reqID string, diarize bool) ([]ASRSegment, int64, error) {
	queryBody := []byte("{}")
	delay := c.pollInterval

	for {
		if err := sleepWithContext(ctx, delay); err != nil {
			return nil, 0, err
		}

		httpStatus, apiCode, apiMsg, retryAfter, rawBody, err := c.doRequest(ctx, c.queryURL, reqID, queryBody)
		if err == nil {
			if httpStatus >= 200 && httpStatus < 300 {
				switch apiCode {
				case "20000000":
					return parseSeedQueryResponseWithDuration(rawBody, diarize)
				case "20000003":
					// Normal silence audio: valid empty transcript, not an error.
					return []ASRSegment{}, 0, nil
				case "20000001", "20000002":
					// Processing / queued: continue polling with gentle backoff.
					delay = nextPollDelay(delay, c.maxPollInterval)
					continue
				}
			}
			err = c.seedStatusToAPIError(httpStatus, apiCode, apiMsg, retryAfter, rawBody)
		}

		retryable, errRetryAfter := isRetryableSeedErr(err)
		if !retryable {
			return nil, 0, err
		}
		// Once a job is accepted, keep retrying transient /query failures with backoff
		// on the SAME X-Api-Request-Id until ctx / overall seed_timeout expires so we
		// never abandon a running billable job and trigger a duplicate /submit.
		if errRetryAfter > delay {
			delay = min(errRetryAfter, c.maxPollInterval)
		} else {
			delay = nextPollDelay(delay, c.maxPollInterval)
		}
	}
}

func nextPollDelay(cur, maxDelay time.Duration) time.Duration {
	if cur <= 0 {
		return maxDelay
	}
	next := cur + cur/2 // 1.5x gentle growth
	if next <= cur {
		next = cur + time.Millisecond
	}
	return min(next, maxDelay)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		default:
			return nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}

func parseSeedQueryResponse(body []byte, diarize bool) ([]ASRSegment, error) {
	segs, _, err := parseSeedQueryResponseWithDuration(body, diarize)
	return segs, err
}

func parseSeedQueryResponseWithDuration(body []byte, diarize bool) ([]ASRSegment, int64, error) {
	if !isJSONObject(body) {
		return nil, 0, errors.New("decode seed_asr response: expected JSON object")
	}
	var parsed seedQueryResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, 0, fmt.Errorf("decode seed_asr response: %w", err)
	}
	if parsed.Result == nil {
		return nil, 0, errors.New("seed_asr response missing required result field")
	}
	durMs := max(int64(0), parsed.AudioInfo.Duration)

	if len(parsed.Result.Utterances) > 0 {
		segments := make([]ASRSegment, 0, len(parsed.Result.Utterances))
		for _, u := range parsed.Result.Utterances {
			text := strings.TrimSpace(u.Text)
			if text == "" {
				continue
			}
			startMs := max(int64(0), u.StartTime)
			endMs := max(startMs, u.EndTime)
			var spk string
			if diarize && u.Additions != nil {
				spk = normalizeSeedSpeaker(u.Additions.Speaker)
			}
			segments = append(segments, ASRSegment{
				StartMs: startMs,
				EndMs:   endMs,
				Speaker: spk,
				Text:    text,
				Words:   parseSeedWords(u.Words, spk),
			})
		}
		return segments, durMs, nil
	}

	if text := strings.TrimSpace(parsed.Result.Text); text != "" {
		return []ASRSegment{{
			StartMs: 0,
			EndMs:   durMs,
			Text:    text,
		}}, durMs, nil
	}
	return []ASRSegment{}, durMs, nil
}

func normalizeSeedSpeaker(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n >= 0 {
			return fmt.Sprintf("spk_%d", n)
		}
		return ""
	}
	if strings.HasPrefix(s, "spk_") {
		return s
	}
	return "spk_" + s
}

func parseSeedWords(rawWords []seedWordRaw, speaker string) []ASRWord {
	if len(rawWords) == 0 {
		return nil
	}
	words := make([]ASRWord, 0, len(rawWords))
	for _, rw := range rawWords {
		text := strings.TrimSpace(rw.Text)
		if text == "" {
			continue
		}
		// Volcano Seed-ASR emits space/separator tokens with start_time=-1, end_time=-1.
		if rw.StartTime < 0 || rw.EndTime < 0 {
			continue
		}
		startMs := rw.StartTime
		endMs := max(startMs, rw.EndTime)
		words = append(words, ASRWord{
			Text:       text,
			StartMs:    startMs,
			EndMs:      endMs,
			Speaker:    speaker,
			Confidence: clampConfidence(rw.Confidence),
		})
	}
	if len(words) == 0 {
		return nil
	}
	return words
}

func newUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("seed_asr: crypto/rand failed: %v", err))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
