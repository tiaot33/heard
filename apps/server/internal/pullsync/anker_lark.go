package pullsync

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	AnkerLarkSourceName            = "anker_lark"
	DefaultAnkerLarkBin            = "lark-cli"
	DefaultAnkerLarkOwnerIDs       = "me"
	DefaultAnkerLarkPageSize       = 30
	MaxAnkerLarkPageSize           = 30
	DefaultAnkerLarkCommandTimeout = 30 * time.Second
	DefaultAnkerLarkMaxFileBytes   = int64(512 << 20)
	MaxAnkerLarkFileBytes          = int64(512 << 20)

	ankerLarkCursorPrefix   = "v1:"
	ankerLarkMaxStdoutBytes = 4 << 20
	ankerLarkMaxStderrBytes = 64 << 10
	ankerLarkCmdWaitDelay   = 2 * time.Second
	ankerLarkMaxRedirects   = 5
	ankerMaxStartSkewBefore = 30 * 24 * time.Hour
	ankerMaxStartSkewAfter  = 5 * time.Minute
	ankerMinRecordingYear   = 2000
	ankerMaxRecordingYear   = 2100
)

type AnkerLarkFilterMode string

const (
	AnkerLarkFilterAnker     AnkerLarkFilterMode = "anker"
	AnkerLarkFilterAudioOnly AnkerLarkFilterMode = "audio_only"
	AnkerLarkFilterAll       AnkerLarkFilterMode = "all"
)

func ParseAnkerLarkFilterMode(raw string) (AnkerLarkFilterMode, error) {
	mode := AnkerLarkFilterMode(strings.ToLower(strings.TrimSpace(raw)))
	if mode == "" {
		return AnkerLarkFilterAnker, nil
	}
	switch mode {
	case AnkerLarkFilterAnker, AnkerLarkFilterAudioOnly, AnkerLarkFilterAll:
		return mode, nil
	default:
		return "", fmt.Errorf("unsupported anker lark filter mode %q (expected anker, audio_only, or all)", raw)
	}
}

type AnkerLarkBinaryStatus struct {
	ConfiguredBin string `json:"configured_bin"`
	ResolvedPath  string `json:"resolved_path,omitempty"`
	Available     bool   `json:"available"`
	Error         string `json:"error,omitempty"`
}

func CheckAnkerLarkBinary(bin string) AnkerLarkBinaryStatus {
	configured := cmp.Or(strings.TrimSpace(bin), DefaultAnkerLarkBin)
	resolved, err := exec.LookPath(configured)
	if err != nil {
		return AnkerLarkBinaryStatus{
			ConfiguredBin: configured,
			Available:     false,
			Error:         err.Error(),
		}
	}
	info, statErr := os.Stat(resolved)
	if statErr != nil {
		return AnkerLarkBinaryStatus{
			ConfiguredBin: configured,
			ResolvedPath:  resolved,
			Available:     false,
			Error:         statErr.Error(),
		}
	}
	if !info.Mode().IsRegular() {
		return AnkerLarkBinaryStatus{
			ConfiguredBin: configured,
			ResolvedPath:  resolved,
			Available:     false,
			Error:         "lark-cli path is not a regular executable file",
		}
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return AnkerLarkBinaryStatus{
			ConfiguredBin: configured,
			ResolvedPath:  resolved,
			Available:     false,
			Error:         "lark-cli file is not executable",
		}
	}
	if absPath, absErr := filepath.Abs(resolved); absErr == nil {
		resolved = absPath
	}
	return AnkerLarkBinaryStatus{
		ConfiguredBin: configured,
		ResolvedPath:  resolved,
		Available:     true,
	}
}

type AnkerLarkConfig struct {
	Bin            string
	Profile        string
	OwnerIDs       string
	FilterMode     AnkerLarkFilterMode
	PageSize       int
	CommandTimeout time.Duration
	MaxFileBytes   int64
	HTTPClient     *http.Client
	Logger         *slog.Logger
}

type AnkerLarkAdapter struct {
	bin            string
	profile        string
	ownerIDs       string
	filterMode     AnkerLarkFilterMode
	pageSize       int
	commandTimeout time.Duration
	maxFileBytes   int64
	httpClient     *http.Client
	logger         *slog.Logger
}

func NewAnkerLarkAdapter(cfg AnkerLarkConfig) (*AnkerLarkAdapter, error) {
	bin := cmp.Or(strings.TrimSpace(cfg.Bin), DefaultAnkerLarkBin)
	ownerIDs := cmp.Or(strings.TrimSpace(cfg.OwnerIDs), DefaultAnkerLarkOwnerIDs)
	mode, err := ParseAnkerLarkFilterMode(string(cfg.FilterMode))
	if err != nil {
		return nil, err
	}

	pageSize := cfg.PageSize
	if pageSize == 0 {
		pageSize = DefaultAnkerLarkPageSize
	}
	if pageSize < 1 || pageSize > MaxAnkerLarkPageSize {
		return nil, fmt.Errorf("anker lark page size must be between 1 and %d, got %d", MaxAnkerLarkPageSize, pageSize)
	}

	cmdTimeout := cfg.CommandTimeout
	if cmdTimeout == 0 {
		cmdTimeout = DefaultAnkerLarkCommandTimeout
	}
	if cmdTimeout < 0 {
		return nil, errors.New("anker lark command timeout must be positive")
	}

	maxBytes := cfg.MaxFileBytes
	if maxBytes == 0 {
		maxBytes = DefaultAnkerLarkMaxFileBytes
	}
	if maxBytes < 1 || maxBytes > MaxAnkerLarkFileBytes {
		return nil, fmt.Errorf("anker lark max file bytes must be between 1 and %d, got %d", MaxAnkerLarkFileBytes, maxBytes)
	}

	var httpClient *http.Client
	if cfg.HTTPClient == nil {
		transport := &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2:     true,
			DisableCompression:    true,
			MaxIdleConns:          8,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: cmdTimeout,
			ExpectContinueTimeout: 1 * time.Second,
		}
		httpClient = &http.Client{
			Transport:     transport,
			CheckRedirect: ankerMediaCheckRedirect,
		}
	} else {
		cloned := *cfg.HTTPClient
		origCheckRedirect := cloned.CheckRedirect
		cloned.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if err := ankerMediaCheckRedirect(req, via); err != nil {
				return err
			}
			if origCheckRedirect != nil {
				return origCheckRedirect(req, via)
			}
			return nil
		}
		httpClient = &cloned
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	return &AnkerLarkAdapter{
		bin:            bin,
		profile:        strings.TrimSpace(cfg.Profile),
		ownerIDs:       ownerIDs,
		filterMode:     mode,
		pageSize:       pageSize,
		commandTimeout: cmdTimeout,
		maxFileBytes:   maxBytes,
		httpClient:     httpClient,
		logger:         logger,
	}, nil
}

func ankerMediaCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > ankerLarkMaxRedirects {
		return fmt.Errorf("stopped after %d redirects", ankerLarkMaxRedirects)
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("disallowed redirect scheme %q", req.URL.Scheme)
	}
	for _, prev := range via {
		if strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
			return errors.New("refused insecure redirect downgrade from https to http")
		}
	}
	req.Header.Del("Referer")
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	return nil
}

func (a *AnkerLarkAdapter) Name() string {
	return AnkerLarkSourceName
}

func (a *AnkerLarkAdapter) cursorScope() string {
	owners := dedupSortedStrings(strings.Split(a.ownerIDs, ","))
	sum := sha256.Sum256([]byte(a.profile + "\x00" + strings.Join(owners, ",")))
	return hex.EncodeToString(sum[:8])
}

type ankerLarkCursor struct {
	Scope              string   `json:"scope,omitempty"`
	SinceMs            int64    `json:"since_ms,omitzero"`
	AtSecTokens        []string `json:"at_sec_tokens,omitempty"`
	PageToken          string   `json:"page_token,omitempty"`
	PendingMaxMs       int64    `json:"pending_max_ms,omitzero"`
	PendingAtSecTokens []string `json:"pending_at_sec_tokens,omitempty"`
}

func decodeAnkerLarkCursor(raw string) (ankerLarkCursor, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ankerLarkCursor{}, nil
	}
	body, ok := strings.CutPrefix(trimmed, ankerLarkCursorPrefix)
	if !ok {
		return ankerLarkCursor{}, errors.New("invalid anker_lark cursor prefix")
	}
	var cur ankerLarkCursor
	if err := json.Unmarshal([]byte(body), &cur); err != nil {
		return ankerLarkCursor{}, fmt.Errorf("decode anker_lark cursor: %w", err)
	}
	if cur.SinceMs < 0 || cur.PendingMaxMs < 0 {
		return ankerLarkCursor{}, errors.New("invalid anker_lark cursor timestamp")
	}
	cur.Scope = strings.TrimSpace(cur.Scope)
	cur.AtSecTokens = dedupSortedStrings(cur.AtSecTokens)
	cur.PendingAtSecTokens = dedupSortedStrings(cur.PendingAtSecTokens)
	return cur, nil
}

func encodeAnkerLarkCursor(cur ankerLarkCursor) (string, error) {
	cur.Scope = strings.TrimSpace(cur.Scope)
	cur.AtSecTokens = dedupSortedStrings(cur.AtSecTokens)
	cur.PendingAtSecTokens = dedupSortedStrings(cur.PendingAtSecTokens)
	if cur.Scope == "" && cur.SinceMs == 0 && len(cur.AtSecTokens) == 0 && cur.PageToken == "" && cur.PendingMaxMs == 0 && len(cur.PendingAtSecTokens) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(cur)
	if err != nil {
		return "", fmt.Errorf("encode anker_lark cursor: %w", err)
	}
	return ankerLarkCursorPrefix + string(raw), nil
}

func observeAnkerPending(cur *ankerLarkCursor, createTimeMs int64, token string) {
	if createTimeMs <= 0 || token == "" {
		return
	}
	newSec := createTimeMs / 1000
	oldSec := cur.PendingMaxMs / 1000
	switch {
	case cur.PendingMaxMs == 0 || newSec > oldSec:
		cur.PendingMaxMs = createTimeMs
		cur.PendingAtSecTokens = []string{token}
	case newSec == oldSec:
		if createTimeMs > cur.PendingMaxMs {
			cur.PendingMaxMs = createTimeMs
		}
		if !slices.Contains(cur.PendingAtSecTokens, token) {
			cur.PendingAtSecTokens = append(cur.PendingAtSecTokens, token)
		}
	}
}

func commitAnkerPending(cur *ankerLarkCursor) {
	if cur.PendingMaxMs > 0 {
		newSec := cur.PendingMaxMs / 1000
		oldSec := cur.SinceMs / 1000
		switch {
		case cur.SinceMs == 0 || newSec > oldSec:
			cur.SinceMs = cur.PendingMaxMs
			cur.AtSecTokens = dedupSortedStrings(cur.PendingAtSecTokens)
		case newSec == oldSec:
			if cur.PendingMaxMs > cur.SinceMs {
				cur.SinceMs = cur.PendingMaxMs
			}
			cur.AtSecTokens = dedupSortedStrings(append(slices.Clone(cur.AtSecTokens), cur.PendingAtSecTokens...))
		}
	}
	cur.PageToken = ""
	cur.PendingMaxMs = 0
	cur.PendingAtSecTokens = nil
}

func dedupSortedStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (a *AnkerLarkAdapter) Poll(ctx context.Context, cursor string) (PollResult, error) {
	cur, err := decodeAnkerLarkCursor(cursor)
	if err != nil {
		return PollResult{}, err
	}
	scope := a.cursorScope()
	scopeChanged := cur.Scope != "" && cur.Scope != scope
	if scopeChanged {
		a.logger.Info("anker_lark cursor scope changed; resetting watermark")
		cur = ankerLarkCursor{Scope: scope}
	}

	searchData, err := a.searchMinutes(ctx, cur)
	if err != nil {
		return PollResult{}, err
	}

	committedAtSec := make(map[string]struct{}, len(cur.AtSecTokens))
	for _, tok := range cur.AtSecTokens {
		committedAtSec[tok] = struct{}{}
	}
	seenInPage := make(map[string]struct{}, len(searchData.Items))

	nextCur := cur
	nextCur.AtSecTokens = slices.Clone(cur.AtSecTokens)
	nextCur.PendingAtSecTokens = slices.Clone(cur.PendingAtSecTokens)

	items := make([]PulledRecording, 0, len(searchData.Items))
	for _, searchItem := range searchData.Items {
		if err := ctx.Err(); err != nil {
			return PollResult{}, err
		}
		token := strings.TrimSpace(searchItem.Token)
		if _, dup := seenInPage[token]; dup {
			continue
		}
		seenInPage[token] = struct{}{}

		if _, alreadyAtSec := committedAtSec[token]; alreadyAtSec {
			continue
		}

		minute, err := a.getMinuteMeta(ctx, token)
		if err != nil {
			return PollResult{}, err
		}
		createTimeMs := int64(minute.CreateTime)
		observeAnkerPending(&nextCur, createTimeMs, token)

		if (a.filterMode == AnkerLarkFilterAnker || a.filterMode == AnkerLarkFilterAudioOnly) && strings.TrimSpace(minute.Cover) != "" {
			continue
		}

		downloadURL, err := a.fetchDownloadURL(ctx, token)
		if err != nil {
			return PollResult{}, err
		}

		media, err := a.headMedia(ctx, token, downloadURL)
		if err != nil {
			return PollResult{}, err
		}

		if !matchesAnkerLarkFilter(a.filterMode, minute.Cover, media.mediaType, media.filename) {
			continue
		}

		if media.hasContentRange {
			return PollResult{}, fmt.Errorf("HEAD media for %s returned unexpected Content-Range on HTTP 200", maskAnkerToken(token))
		}
		if media.contentEncoding != "" && media.contentEncoding != "identity" && media.contentEncoding != "gzip" {
			return PollResult{}, fmt.Errorf("HEAD media for %s returned unsupported Content-Encoding %q", maskAnkerToken(token), media.contentEncoding)
		}
		if media.contentLength == 0 {
			return PollResult{}, fmt.Errorf("HEAD media for %s returned empty content length", maskAnkerToken(token))
		}
		if media.contentLength > a.maxFileBytes {
			return PollResult{}, fmt.Errorf("media for %s exceeds max file size (%d > %d bytes)", maskAnkerToken(token), media.contentLength, a.maxFileBytes)
		}

		codec := detectAnkerCodec(media.mediaType, media.filename)
		origFilename := media.filename
		if origFilename == "" {
			origFilename = strings.ReplaceAll(maskAnkerToken(token), "#", "_") + codecExtensions[codec]
		}

		var durationPtr *int64
		if durMs := int64(minute.Duration); durMs > 0 {
			durationPtr = new(durMs)
		}

		var expectedBytesPtr *int64
		if media.contentLength > 0 && (media.contentEncoding == "" || media.contentEncoding == "identity") {
			expectedBytesPtr = new(media.contentLength)
		}

		startedAt := resolveAnkerStartedAt(origFilename, createTimeMs)
		headExpectedBytes := media.contentLength
		items = append(items, PulledRecording{
			ExternalID:       token,
			DeviceName:       "anker_bean",
			SourceApp:        "feishu_minutes",
			Codec:            codec,
			OriginalFilename: origFilename,
			StartedAt:        startedAt,
			DurationMs:       durationPtr,
			ExpectedBytes:    expectedBytesPtr,
			TitleHint:        strings.TrimSpace(minute.Title),
			Tags:             []string{"anker", "feishu_minutes"},
			OpenAudio: func(openCtx context.Context) (io.ReadCloser, error) {
				return a.openMediaStream(openCtx, token, downloadURL, headExpectedBytes)
			},
		})
	}

	if searchData.HasMore {
		nextPageToken := strings.TrimSpace(searchData.PageToken)
		if nextPageToken == "" {
			return PollResult{}, errors.New("lark-cli minutes +search returned has_more=true with empty page_token")
		}
		nextCur.PageToken = nextPageToken
	} else {
		commitAnkerPending(&nextCur)
	}

	hasWatermark := nextCur.SinceMs > 0 || len(nextCur.AtSecTokens) > 0 || nextCur.PageToken != "" || nextCur.PendingMaxMs > 0 || len(nextCur.PendingAtSecTokens) > 0
	if hasWatermark || scopeChanged {
		nextCur.Scope = scope
	} else {
		nextCur.Scope = ""
	}

	encodedCursor, err := encodeAnkerLarkCursor(nextCur)
	if err != nil {
		return PollResult{}, err
	}

	return PollResult{
		Items:      items,
		NextCursor: encodedCursor,
		HasMore:    searchData.HasMore,
	}, nil
}

type larkCLIEnvelope[T any] struct {
	OK    bool           `json:"ok"`
	Data  T              `json:"data"`
	Code  int            `json:"code"`
	Msg   string         `json:"msg"`
	Error jsontext.Value `json:"error"`
}

type larkCLIErrorObject struct {
	Code    int    `json:"code"`
	Type    string `json:"type"`
	Message string `json:"message"`
	Msg     string `json:"msg"`
}

type larkSearchData struct {
	HasMore   bool             `json:"has_more"`
	PageToken string           `json:"page_token"`
	Items     []larkSearchItem `json:"items"`
}

type larkSearchItem struct {
	Token string `json:"token"`
}

type larkMinuteGetData struct {
	Minute *larkMinuteMeta `json:"minute"`
}

type larkMinuteMeta struct {
	Token      string    `json:"token"`
	Title      string    `json:"title"`
	Cover      string    `json:"cover"`
	CreateTime flexInt64 `json:"create_time"`
	Duration   flexInt64 `json:"duration"`
	OwnerID    string    `json:"owner_id"`
	Status     int       `json:"status"`
}

type larkDownloadURLData struct {
	MinuteToken string `json:"minute_token"`
	DownloadURL string `json:"download_url"`
}

type flexInt64 int64

func (v *flexInt64) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	tok, err := dec.ReadToken()
	if err != nil {
		return err
	}
	switch tok.Kind() {
	case 'n':
		*v = 0
		return nil
	case '"':
		s := strings.TrimSpace(tok.String())
		if s == "" {
			*v = 0
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return fmt.Errorf("parse integer string %q: %w", s, err)
		}
		*v = flexInt64(n)
		return nil
	case '0':
		n, err := strconv.ParseInt(tok.String(), 10, 64)
		if err != nil {
			return fmt.Errorf("parse integer %q: %w", tok.String(), err)
		}
		*v = flexInt64(n)
		return nil
	default:
		return fmt.Errorf("expected string or integer, got %v", tok.Kind())
	}
}

func (a *AnkerLarkAdapter) searchMinutes(ctx context.Context, cur ankerLarkCursor) (larkSearchData, error) {
	args := []string{
		"minutes", "+search",
		"--owner-ids", a.ownerIDs,
		"--page-size", strconv.Itoa(a.pageSize),
		"--json",
	}
	if cur.SinceMs > 0 {
		startRFC3339 := time.Unix(cur.SinceMs/1000, 0).UTC().Format(time.RFC3339)
		args = append(args, "--start", startRFC3339)
	}
	if cur.PageToken != "" {
		args = append(args, "--page-token", cur.PageToken)
	}

	var data larkSearchData
	if err := a.runLarkCLI(ctx, "minutes +search", args, &data); err != nil {
		return larkSearchData{}, err
	}
	for i, item := range data.Items {
		if strings.TrimSpace(item.Token) == "" {
			return larkSearchData{}, fmt.Errorf("lark-cli minutes +search returned item[%d] with empty token", i)
		}
	}
	return data, nil
}

func (a *AnkerLarkAdapter) getMinuteMeta(ctx context.Context, token string) (larkMinuteMeta, error) {
	args := []string{
		"minutes", "minutes", "get",
		"--minute-token", token,
		"--json",
	}
	var data larkMinuteGetData
	if err := a.runLarkCLI(ctx, "minutes get", args, &data); err != nil {
		return larkMinuteMeta{}, err
	}
	if data.Minute == nil {
		return larkMinuteMeta{}, fmt.Errorf("lark-cli minutes get for %s returned empty minute metadata", maskAnkerToken(token))
	}
	if returned := strings.TrimSpace(data.Minute.Token); returned != "" && returned != token {
		return larkMinuteMeta{}, fmt.Errorf("lark-cli minutes get for %s returned mismatched minute token", maskAnkerToken(token))
	}
	if int64(data.Minute.CreateTime) <= 0 {
		return larkMinuteMeta{}, fmt.Errorf("lark-cli minutes get for %s returned missing or invalid create_time", maskAnkerToken(token))
	}
	return *data.Minute, nil
}

func (a *AnkerLarkAdapter) fetchDownloadURL(ctx context.Context, token string) (string, error) {
	args := []string{
		"minutes", "+download",
		"--minute-tokens", token,
		"--url-only",
		"--json",
	}
	var data larkDownloadURLData
	if err := a.runLarkCLI(ctx, "minutes +download", args, &data); err != nil {
		return "", err
	}
	if returned := strings.TrimSpace(data.MinuteToken); returned != "" && returned != token {
		return "", fmt.Errorf("lark-cli minutes +download for %s returned mismatched minute token", maskAnkerToken(token))
	}
	rawURL := strings.TrimSpace(data.DownloadURL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return "", fmt.Errorf("lark-cli minutes +download for %s returned invalid download URL", maskAnkerToken(token))
	}
	return rawURL, nil
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if remaining := b.limit - b.buf.Len(); remaining > 0 {
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
			b.truncated = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (a *AnkerLarkAdapter) runLarkCLI(ctx context.Context, op string, subArgs []string, out any) error {
	fullArgs := make([]string, 0, len(subArgs)+2)
	if a.profile != "" {
		fullArgs = append(fullArgs, "--profile", a.profile)
	}
	fullArgs = append(fullArgs, subArgs...)
	redactedTokens := extractCLIMinuteTokens(subArgs)

	cmdCtx, cancel := context.WithTimeout(ctx, a.commandTimeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, a.bin, fullArgs...)
	configureAnkerCLICommand(cmd)
	cmd.WaitDelay = ankerLarkCmdWaitDelay

	stdout := &limitedBuffer{limit: ankerLarkMaxStdoutBytes}
	stderr := &limitedBuffer{limit: ankerLarkMaxStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()
	if runErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if cmdCtx.Err() != nil {
			return fmt.Errorf("lark-cli %s timed out after %s: %w", op, a.commandTimeout, cmdCtx.Err())
		}
		detail := extractLarkCLIErrorDetail(stdout.buf.Bytes(), stderr.buf.Bytes())
		if detail != "" {
			return fmt.Errorf("lark-cli %s failed: %s", op, sanitizeAnkerCLIError(detail, redactedTokens...))
		}
		return fmt.Errorf("lark-cli %s failed: %s", op, sanitizeAnkerCLIError(runErr.Error(), redactedTokens...))
	}

	if stdout.truncated {
		return fmt.Errorf("lark-cli %s output exceeded %d byte limit", op, ankerLarkMaxStdoutBytes)
	}

	rawOut := bytes.TrimSpace(stdout.buf.Bytes())
	if len(rawOut) == 0 {
		return fmt.Errorf("lark-cli %s returned empty output", op)
	}

	var env larkCLIEnvelope[jsontext.Value]
	if err := json.Unmarshal(rawOut, &env); err != nil {
		return fmt.Errorf("parse lark-cli %s output: %w", op, err)
	}
	if !env.OK || env.Code != 0 {
		detail := formatEnvelopeError(env.Code, env.Msg, env.Error)
		return fmt.Errorf("lark-cli %s returned error: %s", op, sanitizeAnkerCLIError(detail, redactedTokens...))
	}
	trimmedData := bytes.TrimSpace(env.Data)
	if len(trimmedData) == 0 || bytes.Equal(trimmedData, []byte("null")) {
		return fmt.Errorf("lark-cli %s returned empty data payload", op)
	}
	if err := json.Unmarshal(trimmedData, out); err != nil {
		return fmt.Errorf("decode lark-cli %s data: %w", op, err)
	}
	return nil
}

var (
	rePercentEncodedURL  = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*%(?:25)?3a%(?:25)?2f%(?:25)?2f[^\s"'<>\\}\])]+`)
	reCLIMinuteTokenFlag = regexp.MustCompile(`(?i)(--minute-tokens?(?:\s+|=))([^\s"']+)`)
)

func maskAnkerToken(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return "minute#empty"
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "minute#" + hex.EncodeToString(sum[:6])
}

func extractCLIMinuteTokens(args []string) []string {
	var tokens []string
	for i := 0; i < len(args); i++ {
		if (args[i] == "--minute-token" || args[i] == "--minute-tokens") && i+1 < len(args) {
			if v := strings.TrimSpace(args[i+1]); v != "" {
				tokens = append(tokens, v)
			}
			i++
		}
	}
	return tokens
}

func sanitizeAnkerCLIError(msg string, tokens ...string) string {
	s := strings.ReplaceAll(msg, `\/`, "/")
	s = strings.NewReplacer(
		`\u002f`, "/", `\u002F`, "/",
		`\u003f`, "?", `\u003F`, "?",
		`\u003d`, "=", `\u003D`, "=",
		`\u0026`, "&",
	).Replace(s)
	s = rePercentEncodedURL.ReplaceAllString(s, `[REDACTED_URL]`)
	s = reCLIMinuteTokenFlag.ReplaceAllString(s, `${1}[REDACTED]`)
	for _, tok := range tokens {
		if tok != "" {
			s = strings.ReplaceAll(s, tok, maskAnkerToken(tok))
		}
	}
	return SanitizeErrorMessage(s)
}

func extractLarkCLIErrorDetail(stdout, stderr []byte) string {
	for _, candidate := range [][]byte{bytes.TrimSpace(stdout), bytes.TrimSpace(stderr)} {
		if len(candidate) == 0 {
			continue
		}
		var env larkCLIEnvelope[jsontext.Value]
		if err := json.Unmarshal(candidate, &env); err == nil {
			if detail := formatEnvelopeError(env.Code, env.Msg, env.Error); detail != "" {
				return detail
			}
		}
		return string(candidate)
	}
	return ""
}

func formatEnvelopeError(code int, msg string, rawErr jsontext.Value) string {
	errCode := code
	errMsg := strings.TrimSpace(msg)

	if trimmed := bytes.TrimSpace(rawErr); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		var obj larkCLIErrorObject
		if err := json.Unmarshal(trimmed, &obj); err == nil {
			if obj.Code != 0 {
				errCode = obj.Code
			}
			errMsg = cmp.Or(strings.TrimSpace(obj.Message), strings.TrimSpace(obj.Msg), strings.TrimSpace(obj.Type), errMsg)
		} else {
			var str string
			if err := json.Unmarshal(trimmed, &str); err == nil && strings.TrimSpace(str) != "" {
				errMsg = strings.TrimSpace(str)
			}
		}
	}

	switch {
	case errCode != 0 && errMsg != "":
		return fmt.Sprintf("lark error %d: %s", errCode, errMsg)
	case errCode != 0:
		return fmt.Sprintf("lark error %d", errCode)
	case errMsg != "":
		return errMsg
	default:
		return "unknown lark-cli error"
	}
}

type ankerMediaHead struct {
	mediaType       string
	filename        string
	contentLength   int64
	contentEncoding string
	hasContentRange bool
}

func (a *AnkerLarkAdapter) headMedia(ctx context.Context, token, downloadURL string) (ankerMediaHead, error) {
	headCtx, cancel := context.WithTimeout(ctx, a.commandTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(headCtx, http.MethodHead, downloadURL, nil)
	if err != nil {
		return ankerMediaHead{}, fmt.Errorf("build HEAD request for %s", maskAnkerToken(token))
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return ankerMediaHead{}, formatSafeHTTPError(ctx, headCtx, http.MethodHead, token, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return ankerMediaHead{}, fmt.Errorf("HEAD media for %s failed with HTTP %d", maskAnkerToken(token), resp.StatusCode)
	}

	return ankerMediaHead{
		mediaType:       parseContentMediaType(resp.Header.Get("Content-Type")),
		filename:        parseContentDispositionFilename(resp.Header.Get("Content-Disposition")),
		contentLength:   resp.ContentLength,
		contentEncoding: strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))),
		hasContentRange: strings.TrimSpace(resp.Header.Get("Content-Range")) != "",
	}, nil
}

func (a *AnkerLarkAdapter) openMediaStream(ctx context.Context, token, downloadURL string, expectedBytes int64) (io.ReadCloser, error) {
	rc, status, err := a.doMediaGet(ctx, token, downloadURL, expectedBytes)
	if err == nil {
		return rc, nil
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		refreshedURL, refreshErr := a.fetchDownloadURL(ctx, token)
		if refreshErr != nil {
			return nil, refreshErr
		}
		rc2, _, err2 := a.doMediaGet(ctx, token, refreshedURL, expectedBytes)
		return rc2, err2
	}
	return nil, err
}

func (a *AnkerLarkAdapter) doMediaGet(ctx context.Context, token, downloadURL string, expectedBytes int64) (io.ReadCloser, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("build GET request for %s", maskAnkerToken(token))
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, 0, formatSafeHTTPError(ctx, ctx, http.MethodGet, token, err)
	}

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("GET media for %s failed with HTTP %d", maskAnkerToken(token), resp.StatusCode)
	}

	if strings.TrimSpace(resp.Header.Get("Content-Range")) != "" {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("GET media for %s returned unexpected Content-Range on HTTP 200", maskAnkerToken(token))
	}

	if resp.ContentLength < 0 && len(resp.TransferEncoding) == 0 && resp.Close {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("GET media for %s returned unframed HTTP response without Content-Length or chunked encoding", maskAnkerToken(token))
	}

	getMediaType := parseContentMediaType(resp.Header.Get("Content-Type"))
	getFilename := parseContentDispositionFilename(resp.Header.Get("Content-Disposition"))
	if err := validateMediaGetHeaders(token, getMediaType, getFilename); err != nil {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, err
	}

	contentEncoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if contentEncoding != "" && contentEncoding != "identity" && contentEncoding != "gzip" {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("GET media for %s returned unsupported Content-Encoding %q", maskAnkerToken(token), contentEncoding)
	}

	if resp.ContentLength == 0 {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("GET media for %s returned empty content length", maskAnkerToken(token))
	}

	if resp.ContentLength > a.maxFileBytes {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("media for %s exceeds max file size (%d > %d bytes)", maskAnkerToken(token), resp.ContentLength, a.maxFileBytes)
	}

	if !resp.Uncompressed && expectedBytes > 0 && resp.ContentLength >= 0 && resp.ContentLength != expectedBytes {
		_ = resp.Body.Close()
		return nil, resp.StatusCode, fmt.Errorf("GET media for %s content length %d does not match HEAD length %d", maskAnkerToken(token), resp.ContentLength, expectedBytes)
	}

	var exactExpected int64
	if !resp.Uncompressed {
		exactExpected = expectedBytes
		if exactExpected <= 0 && resp.ContentLength > 0 {
			exactExpected = resp.ContentLength
		}
	}

	if contentEncoding == "gzip" && !resp.Uncompressed {
		wire := &boundedMediaReadCloser{
			rc:            resp.Body,
			remaining:     a.maxFileBytes,
			limit:         a.maxFileBytes,
			exactExpected: exactExpected,
		}
		gzr, err := gzip.NewReader(wire)
		if err != nil {
			_ = resp.Body.Close()
			return nil, resp.StatusCode, fmt.Errorf("GET media for %s returned invalid gzip stream: %w", maskAnkerToken(token), err)
		}
		return &boundedMediaReadCloser{
			rc:        &gzipMediaReadCloser{gz: gzr, raw: resp.Body},
			remaining: a.maxFileBytes,
			limit:     a.maxFileBytes,
			checkOgg:  true,
		}, resp.StatusCode, nil
	}

	return &boundedMediaReadCloser{
		rc:            resp.Body,
		remaining:     a.maxFileBytes,
		limit:         a.maxFileBytes,
		exactExpected: exactExpected,
		checkOgg:      true,
	}, resp.StatusCode, nil
}

func validateMediaGetHeaders(token, mediaType, filename string) error {
	if strings.HasPrefix(mediaType, "video/") {
		return fmt.Errorf("GET media for %s returned video content type %q", maskAnkerToken(token), mediaType)
	}
	if mediaType != "" && !isAllowedAudioMediaType(mediaType) {
		return fmt.Errorf("GET media for %s returned incompatible content type %q", maskAnkerToken(token), mediaType)
	}
	if mediaType != "" && mediaType != "application/octet-stream" && detectAnkerCodec(mediaType, filename) == "" {
		return fmt.Errorf("GET media for %s returned unsupported audio content type %q", maskAnkerToken(token), mediaType)
	}
	if ext := filepath.Ext(filename); ext != "" && !isSupportedAudioExt(ext) {
		return fmt.Errorf("GET media for %s returned unsupported media filename extension %q", maskAnkerToken(token), ext)
	}
	return nil
}

func formatSafeHTTPError(parentCtx, reqCtx context.Context, method, token string, err error) error {
	if parentCtx.Err() != nil {
		return parentCtx.Err()
	}
	if reqCtx.Err() != nil {
		return fmt.Errorf("%s media for %s: %w", method, maskAnkerToken(token), reqCtx.Err())
	}
	if uerr, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("%s media for %s: %s", method, maskAnkerToken(token), SanitizeError(uerr.Err))
	}
	return fmt.Errorf("%s media for %s: %s", method, maskAnkerToken(token), SanitizeError(err))
}

type gzipMediaReadCloser struct {
	gz  *gzip.Reader
	raw io.ReadCloser
}

func (g *gzipMediaReadCloser) Read(p []byte) (int, error) {
	return g.gz.Read(p)
}

func (g *gzipMediaReadCloser) Close() error {
	return errors.Join(g.gz.Close(), g.raw.Close())
}

type boundedMediaReadCloser struct {
	rc            io.ReadCloser
	remaining     int64
	limit         int64
	readBytes     int64
	exactExpected int64
	checkOgg      bool
	ogg           oggStreamValidator
}

func (r *boundedMediaReadCloser) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		var extra [1]byte
		n, err := r.rc.Read(extra[:])
		if n > 0 {
			return 0, fmt.Errorf("audio stream exceeded max file size of %d bytes", r.limit)
		}
		if err == io.EOF {
			if verr := r.validateEOF(); verr != nil {
				return 0, verr
			}
		}
		return 0, err
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.rc.Read(p)
	if n > 0 {
		r.remaining -= int64(n)
		r.readBytes += int64(n)
		if r.checkOgg {
			r.ogg.feed(p[:n])
			if r.ogg.corrupt {
				return n, errors.New("audio stream corrupted: invalid Ogg page framing")
			}
		}
	}
	if err == io.EOF {
		if verr := r.validateEOF(); verr != nil {
			return n, verr
		}
	}
	return n, err
}

func (r *boundedMediaReadCloser) validateEOF() error {
	if r.exactExpected > 0 && r.readBytes != r.exactExpected {
		return fmt.Errorf("audio stream truncated: expected %d bytes, got %d", r.exactExpected, r.readBytes)
	}
	if r.checkOgg {
		return r.ogg.finish()
	}
	return nil
}

func (r *boundedMediaReadCloser) Close() error {
	return r.rc.Close()
}

type oggValidatorState uint8

const (
	oggStateProbe oggValidatorState = iota
	oggStateOff
	oggStateHeader
	oggStateLacing
	oggStateBody
)

type oggStreamValidator struct {
	state       oggValidatorState
	hdr         [27]byte
	hdrPos      int
	lacingRem   int
	bodyRem     int
	seenPages   int
	openStreams int
	sawEOS      bool
	corrupt     bool
}

func (v *oggStreamValidator) feed(p []byte) {
	if v.state == oggStateOff || v.corrupt || len(p) == 0 {
		return
	}
	for len(p) > 0 && !v.corrupt && v.state != oggStateOff {
		switch v.state {
		case oggStateProbe:
			n := copy(v.hdr[v.hdrPos:4], p)
			v.hdrPos += n
			p = p[n:]
			if v.hdrPos == 4 {
				if string(v.hdr[:4]) != "OggS" {
					v.state = oggStateOff
					return
				}
				v.state = oggStateHeader
			}
		case oggStateHeader:
			n := copy(v.hdr[v.hdrPos:27], p)
			v.hdrPos += n
			p = p[n:]
			if v.hdrPos == 27 {
				if string(v.hdr[:4]) != "OggS" || v.hdr[4] != 0 {
					v.corrupt = true
					return
				}
				hdrType := v.hdr[5]
				if hdrType&0x02 != 0 {
					v.openStreams++
				}
				if hdrType&0x04 != 0 {
					v.openStreams--
					v.sawEOS = true
				}
				if v.openStreams < 0 {
					v.corrupt = true
					return
				}
				v.lacingRem = int(v.hdr[26])
				v.bodyRem = 0
				if v.lacingRem == 0 {
					v.seenPages++
					v.hdrPos = 0
				} else {
					v.state = oggStateLacing
				}
			}
		case oggStateLacing:
			take := min(v.lacingRem, len(p))
			for i := range take {
				v.bodyRem += int(p[i])
			}
			p = p[take:]
			v.lacingRem -= take
			if v.lacingRem == 0 {
				if v.bodyRem == 0 {
					v.seenPages++
					v.hdrPos = 0
					v.state = oggStateHeader
				} else {
					v.state = oggStateBody
				}
			}
		case oggStateBody:
			skip := min(v.bodyRem, len(p))
			p = p[skip:]
			v.bodyRem -= skip
			if v.bodyRem == 0 {
				v.seenPages++
				v.hdrPos = 0
				v.state = oggStateHeader
			}
		}
	}
}

func (v *oggStreamValidator) finish() error {
	if v.state == oggStateOff || (v.state == oggStateProbe && v.hdrPos < 4) {
		return nil
	}
	if v.corrupt {
		return errors.New("audio stream corrupted: invalid Ogg page framing")
	}
	if v.state != oggStateHeader || v.hdrPos != 0 || v.seenPages == 0 || !v.sawEOS || v.openStreams != 0 {
		return errors.New("audio stream truncated: incomplete Ogg bitstream")
	}
	return nil
}

var reAnkerFilename = regexp.MustCompile(`^(\d{10})_[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}\.(?i:ogg|opus|m4a|mp3|wav|flac)$`)

func matchesAnkerLarkFilter(mode AnkerLarkFilterMode, cover, mediaType, filename string) bool {
	if strings.HasPrefix(mediaType, "video/") || detectAnkerCodec(mediaType, filename) == "" {
		return false
	}
	switch mode {
	case AnkerLarkFilterAnker:
		return strings.TrimSpace(cover) == "" &&
			isAllowedAudioMediaType(mediaType) &&
			reAnkerFilename.MatchString(filename)
	case AnkerLarkFilterAudioOnly:
		return strings.TrimSpace(cover) == "" && isAllowedAudioMediaType(mediaType)
	case AnkerLarkFilterAll:
		return isAllowedAudioMediaType(mediaType)
	default:
		return false
	}
}

func isAllowedAudioMediaType(mediaType string) bool {
	if strings.HasPrefix(mediaType, "audio/") {
		return true
	}
	switch mediaType {
	case "application/ogg", "application/octet-stream", "":
		return true
	default:
		return false
	}
}

func isSupportedAudioExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".ogg", ".opus", ".m4a", ".mp3", ".wav", ".flac":
		return true
	default:
		return false
	}
}

func detectAnkerCodec(mediaType, filename string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".ogg":
		return "ogg_opus"
	case ".opus":
		return "opus"
	case ".m4a":
		return "m4a"
	case ".mp3":
		return "mp3"
	case ".wav":
		return "wav"
	case ".flac":
		return "flac"
	}

	switch mediaType {
	case "audio/ogg", "application/ogg":
		return "ogg_opus"
	case "audio/opus":
		return "opus"
	case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac":
		return "m4a"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/wav", "audio/x-wav", "audio/wave", "audio/vnd.wave":
		return "wav"
	case "audio/flac", "audio/x-flac":
		return "flac"
	default:
		return ""
	}
}

func parseContentMediaType(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if mt, _, err := mime.ParseMediaType(trimmed); err == nil {
		return strings.ToLower(strings.TrimSpace(mt))
	}
	before, _, _ := strings.Cut(trimmed, ";")
	return strings.ToLower(strings.TrimSpace(before))
}

func parseContentDispositionFilename(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(trimmed); err == nil {
		return sanitizeMediaFilename(params["filename"])
	}
	var plainName, extName string
	for part := range strings.SplitSeq(trimmed, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(k))
		val := strings.Trim(strings.TrimSpace(v), `"`)
		if key == "filename*" {
			if _, encoded, hasTicks := strings.Cut(val, "''"); hasTicks {
				if decoded, err := url.PathUnescape(encoded); err == nil {
					if name := sanitizeMediaFilename(decoded); name != "" {
						extName = name
					}
				}
			}
		} else if key == "filename" && plainName == "" {
			plainName = sanitizeMediaFilename(val)
		}
	}
	return cmp.Or(extName, plainName)
}

func sanitizeMediaFilename(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	normalized := strings.ReplaceAll(trimmed, `\`, "/")
	base := strings.TrimSpace(filepath.Base(normalized))
	if base == "" || base == "." || base == ".." || base == "/" {
		return ""
	}
	return base
}

func resolveAnkerStartedAt(filename string, createTimeMs int64) time.Time {
	var createTime time.Time
	if createTimeMs > 0 {
		createTime = time.UnixMilli(createTimeMs).UTC()
	}

	if m := reAnkerFilename.FindStringSubmatch(filename); len(m) == 2 {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			ts := time.Unix(sec, 0).UTC()
			if ts.Year() >= ankerMinRecordingYear && ts.Year() <= ankerMaxRecordingYear {
				if createTime.IsZero() || (!ts.Before(createTime.Add(-ankerMaxStartSkewBefore)) && !ts.After(createTime.Add(ankerMaxStartSkewAfter))) {
					return ts
				}
			}
		}
	}
	return createTime
}
