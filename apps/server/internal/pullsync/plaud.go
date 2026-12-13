package pullsync

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	PlaudSourceName            = "plaud"
	DefaultPlaudAPIBaseURL     = "https://platform.plaud.ai/developer/api"
	DefaultPlaudReadAPIBaseURL = "https://mcp.plaud.ai"
	DefaultPlaudMaxFileBytes   = int64(512 << 20)

	defaultPlaudPageLimit       = 50
	maxPlaudPageLimit           = 100
	defaultPlaudRefreshMargin   = 60 * time.Second
	defaultPlaudDownloadRetries = 2
	defaultPlaudAPITimeout      = 30 * time.Second
	maxPlaudAPIResponseBytes    = 4 << 20
	maxPlaudErrorBodyBytes      = 4 << 10
	maxPlaudDownloadRedirects   = 3
	plaudListCursorPrefix       = "v2list:"
)

var (
	ErrPlaudAuthRequired    = errors.New("plaud authorization required")
	ErrPlaudFileTooLarge    = errors.New("plaud audio exceeds maximum size limit")
	ErrPlaudDownloadExpired = errors.New("plaud temporary download link expired or rejected")
)

type PlaudTokenSet struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitzero"`
	Scope        string `json:"scope,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	AuthMode     string `json:"auth_mode,omitempty"`
}

type PlaudTokenSummary struct {
	TokenFile       string `json:"token_file"`
	Present         bool   `json:"present"`
	AuthMode        string `json:"auth_mode,omitempty"`
	HasRefreshToken bool   `json:"has_refresh_token"`
	HasClientID     bool   `json:"has_client_id"`
	Scope           string `json:"scope,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	Expired         bool   `json:"expired"`
	Permissions     string `json:"permissions,omitempty"`
}

type PlaudTokenStore struct {
	path string
}

func NewPlaudTokenStore(path string) (*PlaudTokenStore, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("plaud token file path must not be empty")
	}
	return &PlaudTokenStore{path: trimmed}, nil
}

func (s *PlaudTokenStore) Path() string {
	return s.path
}

func (s *PlaudTokenStore) Load() (PlaudTokenSet, error) {
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PlaudTokenSet{}, fmt.Errorf("%w: token file not found (run 'npx @plaud-ai/cli login' and import via 'heard plaud import-token')", ErrPlaudAuthRequired)
		}
		return PlaudTokenSet{}, fmt.Errorf("stat plaud token file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return PlaudTokenSet{}, errors.New("plaud token file must not be a symlink")
	}
	if info.IsDir() {
		return PlaudTokenSet{}, errors.New("plaud token path must be a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		if chmodErr := os.Chmod(s.path, 0o600); chmodErr != nil {
			return PlaudTokenSet{}, fmt.Errorf("tighten plaud token file permissions to 0600: %w", chmodErr)
		}
	}

	raw, err := os.ReadFile(s.path)
	if err != nil {
		return PlaudTokenSet{}, fmt.Errorf("read plaud token file: %w", err)
	}
	var tok PlaudTokenSet
	if err := json.Unmarshal(raw, &tok); err != nil {
		return PlaudTokenSet{}, fmt.Errorf("parse plaud token file: invalid JSON")
	}
	tok.AccessToken = strings.TrimSpace(tok.AccessToken)
	tok.RefreshToken = strings.TrimSpace(tok.RefreshToken)
	tok.TokenType = cmp.Or(strings.TrimSpace(tok.TokenType), "Bearer")
	tok.Scope = strings.TrimSpace(tok.Scope)
	tok.ClientID = strings.TrimSpace(tok.ClientID)
	tok.AuthMode = normalizePlaudAuthMode(tok.AuthMode)
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return PlaudTokenSet{}, fmt.Errorf("%w: token file contains neither access_token nor refresh_token", ErrPlaudAuthRequired)
	}
	return tok, nil
}

func (s *PlaudTokenStore) Save(tok PlaudTokenSet) error {
	tok.AccessToken = strings.TrimSpace(tok.AccessToken)
	tok.RefreshToken = strings.TrimSpace(tok.RefreshToken)
	tok.TokenType = cmp.Or(strings.TrimSpace(tok.TokenType), "Bearer")
	tok.Scope = strings.TrimSpace(tok.Scope)
	tok.ClientID = strings.TrimSpace(tok.ClientID)
	tok.AuthMode = normalizePlaudAuthMode(tok.AuthMode)
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return errors.New("cannot save empty plaud token set")
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create plaud token directory: %w", err)
	}

	data, err := json.Marshal(tok, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal plaud token set: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".plaud-tokens-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp plaud token file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp plaud token file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp plaud token file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp plaud token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp plaud token file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("replace plaud token file: %w", err)
	}
	cleanupTmp = false
	if err := os.Chmod(s.path, 0o600); err != nil {
		return fmt.Errorf("verify plaud token file permissions: %w", err)
	}
	return nil
}

func ImportPlaudTokenFile(srcPath, dstPath, clientIDOverride string) (PlaudTokenSummary, error) {
	srcPath = strings.TrimSpace(srcPath)
	if srcPath == "" {
		return PlaudTokenSummary{}, errors.New("source token file path is required")
	}
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return PlaudTokenSummary{}, fmt.Errorf("read source plaud token file: %w", err)
	}
	var tok PlaudTokenSet
	if err := json.Unmarshal(raw, &tok); err != nil {
		return PlaudTokenSummary{}, errors.New("source plaud token file is not valid JSON")
	}
	tok.AccessToken = strings.TrimSpace(tok.AccessToken)
	tok.RefreshToken = strings.TrimSpace(tok.RefreshToken)
	tok.TokenType = cmp.Or(strings.TrimSpace(tok.TokenType), "Bearer")
	tok.Scope = strings.TrimSpace(tok.Scope)
	tok.ClientID = cmp.Or(strings.TrimSpace(clientIDOverride), strings.TrimSpace(tok.ClientID))
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return PlaudTokenSummary{}, errors.New("source plaud token file contains neither access_token nor refresh_token")
	}

	if tok.ClientID == "" {
		tok.ClientID = readSiblingOAuthClientID(filepath.Dir(srcPath))
	}
	if tok.AuthMode == "" {
		tok.AuthMode = inferPlaudAuthMode(tok, "")
	}

	store, err := NewPlaudTokenStore(dstPath)
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	if err := store.Save(tok); err != nil {
		return PlaudTokenSummary{}, err
	}
	return InspectPlaudTokenFile(dstPath, time.Now().UTC())
}

func InspectPlaudTokenFile(path string, now time.Time) (PlaudTokenSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	summary := PlaudTokenSummary{TokenFile: strings.TrimSpace(path)}
	info, err := os.Lstat(summary.TokenFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return summary, nil
		}
		return PlaudTokenSummary{}, fmt.Errorf("stat plaud token file: %w", err)
	}
	summary.Permissions = fmt.Sprintf("%04o", info.Mode().Perm())
	store, err := NewPlaudTokenStore(summary.TokenFile)
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	tok, err := store.Load()
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	if refreshedInfo, statErr := os.Lstat(summary.TokenFile); statErr == nil {
		summary.Permissions = fmt.Sprintf("%04o", refreshedInfo.Mode().Perm())
	}
	summary.Present = true
	summary.AuthMode = inferPlaudAuthMode(tok, "")
	summary.HasRefreshToken = tok.RefreshToken != ""
	summary.HasClientID = tok.ClientID != ""
	summary.Scope = tok.Scope
	if exp := tokenExpiryTime(tok); !exp.IsZero() {
		summary.ExpiresAt = exp.UTC().Format(time.RFC3339)
		summary.Expired = !now.Before(exp)
	}
	return summary, nil
}

func DefaultPlaudCLITokenPath(homeDir string) string {
	if strings.TrimSpace(homeDir) == "" {
		return ""
	}
	candidates := []string{
		filepath.Join(homeDir, ".plaud", "tokens-identity.json"),
		filepath.Join(homeDir, ".plaud", "tokens.json"),
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p
		}
	}
	return candidates[0]
}

func readSiblingOAuthClientID(dir string) string {
	for _, name := range []string{"oauth-client-cli.json", "oauth-client-mcp.json", "oauth-client.json"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		var reg struct {
			ClientID string `json:"client_id"`
		}
		if err := json.Unmarshal(raw, &reg); err == nil && strings.TrimSpace(reg.ClientID) != "" {
			return strings.TrimSpace(reg.ClientID)
		}
	}
	return ""
}

type PlaudAdapterConfig struct {
	APIBaseURL         string
	ReadAPIBaseURL     string
	RefreshURL         string
	TokenFile          string
	ClientID           string
	ClientSecret       string
	AuthMode           string
	PageLimit          int
	MaxFileBytes       int64
	MaxDownloadRetries int
	RefreshMargin      time.Duration
	HTTPClient         *http.Client
	DownloadClient     *http.Client
	Now                func() time.Time
}

type PlaudAdapter struct {
	apiBaseURL         string
	readAPIBaseURL     string
	refreshURL         string
	tokenStore         *PlaudTokenStore
	clientID           string
	clientSecret       string
	authMode           string
	pageLimit          int
	maxFileBytes       int64
	maxDownloadRetries int
	refreshMargin      time.Duration
	apiClient          *http.Client
	downloadClient     *http.Client
	now                func() time.Time

	tokenMu sync.Mutex
}

func NewPlaudAdapter(cfg PlaudAdapterConfig) (*PlaudAdapter, error) {
	apiBase := strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.APIBaseURL), DefaultPlaudAPIBaseURL), "/")
	if err := validatePlaudBaseURL("api_base_url", apiBase); err != nil {
		return nil, err
	}

	readBase := strings.TrimRight(strings.TrimSpace(cfg.ReadAPIBaseURL), "/")
	if readBase == "" {
		if apiBase == DefaultPlaudAPIBaseURL {
			readBase = DefaultPlaudReadAPIBaseURL
		} else {
			readBase = apiBase
		}
	} else if err := validatePlaudBaseURL("read_api_base_url", readBase); err != nil {
		return nil, err
	}

	refreshURL := strings.TrimRight(strings.TrimSpace(cfg.RefreshURL), "/")
	if refreshURL != "" {
		if err := validatePlaudBaseURL("refresh_url", refreshURL); err != nil {
			return nil, err
		}
	}

	store, err := NewPlaudTokenStore(cfg.TokenFile)
	if err != nil {
		return nil, err
	}

	pageLimit := cfg.PageLimit
	if pageLimit <= 0 {
		pageLimit = defaultPlaudPageLimit
	}
	pageLimit = min(pageLimit, maxPlaudPageLimit)

	maxFileBytes := cfg.MaxFileBytes
	if maxFileBytes <= 0 {
		maxFileBytes = DefaultPlaudMaxFileBytes
	}
	if maxFileBytes > DefaultPlaudMaxFileBytes {
		return nil, fmt.Errorf("plaud max_file_bytes %d exceeds hard limit %d", maxFileBytes, DefaultPlaudMaxFileBytes)
	}

	maxRetries := cfg.MaxDownloadRetries
	if maxRetries < 0 {
		maxRetries = 0
	} else if maxRetries == 0 {
		maxRetries = defaultPlaudDownloadRetries
	}

	refreshMargin := cfg.RefreshMargin
	if refreshMargin <= 0 {
		refreshMargin = defaultPlaudRefreshMargin
	}

	apiClient := cfg.HTTPClient
	if apiClient == nil {
		apiClient = &http.Client{Timeout: defaultPlaudAPITimeout}
	}

	downloadClient := cfg.DownloadClient
	if downloadClient == nil {
		if cfg.HTTPClient != nil {
			downloadClient = cloneClientForStreaming(cfg.HTTPClient)
		} else {
			downloadClient = defaultStreamingDownloadClient()
		}
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	return &PlaudAdapter{
		apiBaseURL:         apiBase,
		readAPIBaseURL:     readBase,
		refreshURL:         refreshURL,
		tokenStore:         store,
		clientID:           strings.TrimSpace(cfg.ClientID),
		clientSecret:       strings.TrimSpace(cfg.ClientSecret),
		authMode:           normalizePlaudAuthMode(cfg.AuthMode),
		pageLimit:          pageLimit,
		maxFileBytes:       maxFileBytes,
		maxDownloadRetries: maxRetries,
		refreshMargin:      refreshMargin,
		apiClient:          apiClient,
		downloadClient:     downloadClient,
		now:                nowFn,
	}, nil
}

func defaultStreamingDownloadClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          16,
		},
		CheckRedirect: plaudDownloadRedirectPolicy,
	}
}

func cloneClientForStreaming(src *http.Client) *http.Client {
	return &http.Client{
		Transport:     src.Transport,
		CheckRedirect: plaudDownloadRedirectPolicy,
	}
}

func plaudDownloadRedirectPolicy(req *http.Request, via []*http.Request) error {
	if len(via) >= maxPlaudDownloadRedirects {
		return errors.New("stopped after too many redirects")
	}
	if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
		return errors.New("unsupported redirect scheme")
	}
	if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return errors.New("refusing https to http redirect downgrade")
	}
	if req.URL.User != nil {
		return errors.New("redirect URL must not contain credentials")
	}
	req.Header.Del("Authorization")
	return nil
}

func (a *PlaudAdapter) Name() string {
	return PlaudSourceName
}

func (a *PlaudAdapter) Poll(ctx context.Context, cursor string) (PollResult, error) {
	if strings.HasPrefix(cursor, plaudListCursorPrefix) {
		return a.pollListRecordings(ctx, cursor)
	}

	reqBody := plaudChangesRequest{
		Cursor: cursor,
		Limit:  a.pageLimit,
	}
	var resp plaudChangesResponse
	if err := a.callV2Read(ctx, "get_changes", reqBody, &resp); err != nil {
		if apiErr, ok := errors.AsType[*plaudAPIError](err); ok && (apiErr.StatusCode == http.StatusNotImplemented || apiErr.Code == "UNSUPPORTED") {
			if cursor == "" {
				return a.pollListRecordings(ctx, "")
			}
		}
		return PollResult{}, err
	}

	nextCursor := cmp.Or(strings.TrimSpace(resp.NextCursor), strings.TrimSpace(resp.Checkpoint))
	if resp.HasMore {
		if nextCursor == "" {
			return PollResult{}, errors.New("plaud get_changes returned has_more=true without next_cursor")
		}
		if nextCursor == cursor {
			return PollResult{}, errors.New("plaud get_changes returned non-advancing cursor with has_more=true")
		}
	}

	nodesByID := make(map[string]plaudChangeNode, len(resp.Nodes))
	for _, n := range resp.Nodes {
		if id := strings.TrimSpace(n.NodeID); id != "" {
			nodesByID[id] = n
		}
	}

	items := make([]PulledRecording, 0, len(resp.Files))
	for _, f := range resp.Files {
		rec, ok := a.mapChangeFileToRecording(f, nodesByID)
		if !ok {
			continue
		}
		if rec.Codec == "" && inferCodecFromMIMEOrFilename("", rec.OriginalFilename) == "" {
			if err := a.enrichRecordingMetadata(ctx, &rec); err != nil {
				return PollResult{}, err
			}
		}
		items = append(items, rec)
	}

	return PollResult{
		Items:      items,
		NextCursor: nextCursor,
		HasMore:    resp.HasMore,
	}, nil
}

func (a *PlaudAdapter) pollListRecordings(ctx context.Context, cursor string) (PollResult, error) {
	sinceMs, maxSeenMs, pageCursor, err := decodeListCursor(cursor)
	if err != nil {
		return PollResult{}, err
	}

	reqBody := plaudListRecordingsRequest{
		Limit:     a.pageLimit,
		Cursor:    pageCursor,
		StartDate: sinceMs,
	}
	var resp plaudListRecordingsResponse
	if err := a.callV2Read(ctx, "list_recordings", reqBody, &resp); err != nil {
		return PollResult{}, err
	}

	items := make([]PulledRecording, 0, len(resp.Recordings))
	for _, r := range resp.Recordings {
		fileID := strings.TrimSpace(r.FileID)
		if fileID == "" {
			continue
		}
		startedAt := firstNonZeroTime(
			parseFlexibleTime(r.StartAtMs),
			parseFlexibleTime(r.StartAt),
			parseFlexibleTime(r.CreatedAtMs),
			parseFlexibleTime(r.CreatedAt),
		)
		if createdMs, ok := parseFlexibleInt64(r.CreatedAtMs); ok && createdMs > maxSeenMs {
			maxSeenMs = createdMs
		} else if !startedAt.IsZero() && startedAt.UnixMilli() > maxSeenMs {
			maxSeenMs = startedAt.UnixMilli()
		}

		var durationPtr *int64
		if d, ok := parseFlexibleInt64(r.DurationMs); ok && d > 0 {
			durationPtr = new(d)
		}
		var endedAt *time.Time
		if !startedAt.IsZero() && durationPtr != nil && *durationPtr > 0 {
			endedAt = new(startedAt.Add(time.Duration(*durationPtr) * time.Millisecond))
		}

		rec := PulledRecording{
			ExternalID: fileID,
			DeviceName: PlaudSourceName,
			SourceApp:  PlaudSourceName,
			StartedAt:  startedAt,
			EndedAt:    endedAt,
			DurationMs: durationPtr,
			TitleHint:  strings.TrimSpace(r.Name),
			OpenAudio: func(dlCtx context.Context) (io.ReadCloser, error) {
				return a.openRecordingAudio(dlCtx, fileID)
			},
		}
		if err := a.enrichRecordingMetadata(ctx, &rec); err != nil {
			return PollResult{}, err
		}
		items = append(items, rec)
	}

	rawNext := strings.TrimSpace(resp.NextCursor)
	if rawNext != "" {
		nextCur := encodeListCursor(sinceMs, max(sinceMs, maxSeenMs), rawNext)
		if nextCur == cursor {
			return PollResult{}, errors.New("plaud list_recordings returned non-advancing cursor")
		}
		return PollResult{
			Items:      items,
			NextCursor: nextCur,
			HasMore:    true,
		}, nil
	}

	nextSince := max(sinceMs, maxSeenMs)
	return PollResult{
		Items:      items,
		NextCursor: encodeListCursor(nextSince, 0, ""),
		HasMore:    false,
	}, nil
}

func (a *PlaudAdapter) mapChangeFileToRecording(f plaudChangeFile, nodesByID map[string]plaudChangeNode) (PulledRecording, bool) {
	fileID := strings.TrimSpace(f.Meta.FileID)
	if fileID == "" {
		return PulledRecording{}, false
	}

	node, hasNode := nodesByID[strings.TrimSpace(f.Meta.NodeID)]
	if hasNode && (node.IsDeleted || isNonEmptyJSONObject(node.TrashInfo)) {
		return PulledRecording{}, false
	}

	audioObj, audioCount := selectAudioChangeObject(f.Objects)
	hasAudioObj := audioCount > 0
	fileType := strings.ToUpper(strings.TrimSpace(f.Meta.FileType))
	if !hasAudioObj {
		if fileType != "" && fileType != "REC" {
			return PulledRecording{}, false
		}
		if fileType == "" && len(f.Objects) > 0 {
			return PulledRecording{}, false
		}
	}

	startedAt := firstNonZeroTime(
		parseFlexibleTime(f.Meta.StartTime),
		parseFlexibleTime(f.Meta.StartAtMs),
		parseFlexibleTime(f.Meta.CreatedAt),
		parseFlexibleTime(node.CreatedAtShowMs),
		parseFlexibleTime(node.CreatedAtMs),
		parseFlexibleTime(node.CreatedAt),
	)

	var durationPtr *int64
	if d, ok := parseFlexibleInt64(f.Meta.DurationMs); ok && d > 0 {
		durationPtr = new(d)
	} else if d, ok := parseFlexibleInt64(f.Meta.Duration); ok && d > 0 {
		durationPtr = new(d)
	}

	var endedAt *time.Time
	if !startedAt.IsZero() && durationPtr != nil && *durationPtr > 0 {
		endedAt = new(startedAt.Add(time.Duration(*durationPtr) * time.Millisecond))
	}

	var expectedBytes *int64
	if audioCount == 1 {
		if sz, ok := parseFlexibleInt64(audioObj.ObjectSize); ok && sz > 0 {
			expectedBytes = new(sz)
		}
	}

	origName := strings.TrimSpace(f.Meta.OriginalFilename)
	codec := inferCodecFromMIMEOrFilename(audioObj.MimeType, origName)
	if origName == "" && codec != "" {
		if ext, ok := codecExtensions[codec]; ok {
			origName = safeLogIdentifier(fileID) + ext
		}
	}

	titleHint := cmp.Or(strings.TrimSpace(f.Meta.Name), strings.TrimSpace(node.Name))

	return PulledRecording{
		ExternalID:       fileID,
		DeviceName:       PlaudSourceName,
		SourceApp:        PlaudSourceName,
		Codec:            codec,
		OriginalFilename: origName,
		StartedAt:        startedAt,
		EndedAt:          endedAt,
		DurationMs:       durationPtr,
		ExpectedBytes:    expectedBytes,
		TitleHint:        titleHint,
		OpenAudio: func(dlCtx context.Context) (io.ReadCloser, error) {
			return a.openRecordingAudio(dlCtx, fileID)
		},
	}, true
}

func (a *PlaudAdapter) enrichRecordingMetadata(ctx context.Context, rec *PulledRecording) error {
	var detail plaudGetRecordingResponse
	if err := a.callV2Read(ctx, "get_recording", plaudGetRecordingRequest{
		FileID:           rec.ExternalID,
		IncludeDownloads: false,
	}, &detail); err != nil {
		return fmt.Errorf("fetch recording metadata: %w", err)
	}

	if rec.TitleHint == "" {
		rec.TitleHint = strings.TrimSpace(detail.Metadata.Name)
	}
	if rec.OriginalFilename == "" {
		rec.OriginalFilename = strings.TrimSpace(detail.Metadata.OriginalFilename)
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = firstNonZeroTime(
			parseFlexibleTime(detail.Metadata.StartAtMs),
			parseFlexibleTime(detail.Metadata.CreatedAtMs),
		)
	}
	if rec.DurationMs == nil {
		if d, ok := parseFlexibleInt64(detail.Metadata.DurationMs); ok && d > 0 {
			rec.DurationMs = new(d)
		}
	}
	if rec.EndedAt == nil && !rec.StartedAt.IsZero() && rec.DurationMs != nil && *rec.DurationMs > 0 {
		rec.EndedAt = new(rec.StartedAt.Add(time.Duration(*rec.DurationMs) * time.Millisecond))
	}

	var audioMIME string
	for _, want := range plaudAudioTypePriority {
		for _, c := range detail.Contents {
			if strings.EqualFold(strings.TrimSpace(c.ContentType), want) {
				audioMIME = strings.TrimSpace(c.MimeType)
				break
			}
		}
		if audioMIME != "" {
			break
		}
	}
	if rec.Codec == "" {
		rec.Codec = inferCodecFromMIMEOrFilename(audioMIME, rec.OriginalFilename)
	}
	if rec.OriginalFilename == "" && rec.Codec != "" {
		if ext, ok := codecExtensions[rec.Codec]; ok {
			rec.OriginalFilename = safeLogIdentifier(rec.ExternalID) + ext
		}
	}
	return nil
}

func (a *PlaudAdapter) openRecordingAudio(ctx context.Context, fileID string) (io.ReadCloser, error) {
	var lastExpiredStatus int
	for attempt := range a.maxDownloadRetries + 1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var rec plaudGetRecordingResponse
		if err := a.callV2Read(ctx, "get_recording", plaudGetRecordingRequest{
			FileID:           fileID,
			IncludeDownloads: true,
		}, &rec); err != nil {
			return nil, fmt.Errorf("fetch recording download link: %w", err)
		}

		audioObj, err := selectDownloadableAudio(rec.Contents)
		if err != nil {
			return nil, err
		}
		if sz, ok := parseFlexibleInt64(audioObj.ObjectSize); ok && sz > a.maxFileBytes {
			return nil, fmt.Errorf("%w: reported object_size %d exceeds %d bytes", ErrPlaudFileTooLarge, sz, a.maxFileBytes)
		}
		if err := validateDownloadURL(audioObj.DownloadURL); err != nil {
			return nil, err
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, audioObj.DownloadURL, nil)
		if err != nil {
			return nil, errors.New("build plaud audio download request failed")
		}

		resp, err := a.downloadClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("download plaud audio: %s", sanitizePlaudError(err))
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusGone {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			lastExpiredStatus = resp.StatusCode
			if attempt < a.maxDownloadRetries {
				continue
			}
			return nil, fmt.Errorf("%w: HTTP %d after %d attempts", ErrPlaudDownloadExpired, lastExpiredStatus, attempt+1)
		}

		if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("download plaud audio failed: HTTP %d", resp.StatusCode)
		}

		if resp.ContentLength > a.maxFileBytes {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: content-length %d exceeds %d bytes", ErrPlaudFileTooLarge, resp.ContentLength, a.maxFileBytes)
		}

		return &limitedAudioReadCloser{
			rc:    resp.Body,
			limit: a.maxFileBytes,
		}, nil
	}

	return nil, fmt.Errorf("%w: HTTP %d", ErrPlaudDownloadExpired, lastExpiredStatus)
}

type limitedAudioReadCloser struct {
	rc    io.ReadCloser
	read  int64
	limit int64
}

func (l *limitedAudioReadCloser) Read(p []byte) (int, error) {
	if l.read > l.limit {
		return 0, fmt.Errorf("%w: stream exceeded %d bytes", ErrPlaudFileTooLarge, l.limit)
	}
	remaining := l.limit - l.read
	maxReq := remaining + 1
	if int64(len(p)) > maxReq {
		p = p[:maxReq]
	}
	n, err := l.rc.Read(p)
	l.read += int64(n)
	if l.read > l.limit {
		_ = l.rc.Close()
		return 0, fmt.Errorf("%w: stream exceeded %d bytes", ErrPlaudFileTooLarge, l.limit)
	}
	return n, err
}

func (l *limitedAudioReadCloser) Close() error {
	return l.rc.Close()
}

type plaudAPIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *plaudAPIError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("plaud API HTTP %d (%s): %s", e.StatusCode, e.Code, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("plaud API HTTP %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("plaud API HTTP %d", e.StatusCode)
}

func (a *PlaudAdapter) callV2Read(ctx context.Context, operation string, reqPayload, respOut any) error {
	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return fmt.Errorf("marshal plaud %s request: %w", operation, err)
	}

	var failedToken string
	for attempt := range 2 {
		token, err := a.getAccessToken(ctx, failedToken)
		if err != nil {
			return err
		}

		endpoint := a.readAPIBaseURL + "/api/v2/read/" + operation
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return fmt.Errorf("build plaud %s request: %s", operation, sanitizePlaudError(err))
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := a.apiClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("plaud %s request failed: %s", operation, sanitizePlaudError(err))
		}

		raw, readErr := readBoundedBody(resp.Body, maxPlaudAPIResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read plaud %s response: %w", operation, readErr)
		}

		if resp.StatusCode == http.StatusUnauthorized {
			if attempt == 0 {
				failedToken = token
				continue
			}
			return fmt.Errorf("%w: plaud %s returned HTTP 401 after token refresh", ErrPlaudAuthRequired, operation)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			apiErr := parsePlaudAPIError(resp.StatusCode, raw)
			if apiErr.Code == "AUTH_REQUIRED" {
				if attempt == 0 {
					failedToken = token
					continue
				}
				return fmt.Errorf("%w: %s", ErrPlaudAuthRequired, apiErr.Error())
			}
			return apiErr
		}

		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("decode plaud %s JSON response: %w", operation, err)
		}
		return nil
	}

	return fmt.Errorf("%w: plaud %s unauthorized", ErrPlaudAuthRequired, operation)
}

func (a *PlaudAdapter) getAccessToken(ctx context.Context, failedToken string) (string, error) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()

	tok, err := a.tokenStore.Load()
	if err != nil {
		return "", err
	}

	now := a.now().UTC()
	forceRefresh := failedToken != "" && tok.AccessToken == failedToken
	needsRefresh := forceRefresh || tok.AccessToken == "" || isTokenExpiringSoon(tok, now, a.refreshMargin)
	if !needsRefresh {
		return tok.AccessToken, nil
	}

	if tok.RefreshToken == "" {
		return "", fmt.Errorf("%w: access token expired and no refresh_token is stored; run 'npx @plaud-ai/cli login' and re-import via 'heard plaud import-token'", ErrPlaudAuthRequired)
	}
	if isJWTExpired(tok.RefreshToken, now) {
		return "", fmt.Errorf("%w: refresh_token has expired; run 'npx @plaud-ai/cli login' and re-import via 'heard plaud import-token'", ErrPlaudAuthRequired)
	}

	updated, err := a.refreshTokenLocked(ctx, tok, now)
	if err != nil {
		return "", err
	}
	return updated.AccessToken, nil
}

func (a *PlaudAdapter) refreshTokenLocked(ctx context.Context, tok PlaudTokenSet, now time.Time) (PlaudTokenSet, error) {
	mode := cmp.Or(a.authMode, tok.AuthMode, inferPlaudAuthMode(tok, a.clientID))
	clientID := cmp.Or(a.clientID, tok.ClientID)

	form := url.Values{}
	var endpoint string
	if mode == "oauth2" {
		if clientID == "" {
			return PlaudTokenSet{}, fmt.Errorf("%w: oauth2 token refresh requires client_id (import from ~/.plaud with oauth-client-cli.json or set --plaud-client-id)", ErrPlaudAuthRequired)
		}
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", tok.RefreshToken)
		form.Set("client_id", clientID)
		if a.clientSecret != "" {
			form.Set("client_secret", a.clientSecret)
		}
		if a.readAPIBaseURL != "" {
			form.Set("resource", a.readAPIBaseURL+"/mcp")
		}
		endpoint = cmp.Or(a.refreshURL, a.readAPIBaseURL+"/token")
	} else {
		form.Set("refresh_token", tok.RefreshToken)
		endpoint = cmp.Or(a.refreshURL, a.apiBaseURL+"/oauth/third-party/access-token/refresh")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return PlaudTokenSet{}, fmt.Errorf("build plaud token refresh request: %s", sanitizePlaudError(err))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := a.apiClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return PlaudTokenSet{}, ctx.Err()
		}
		return PlaudTokenSet{}, fmt.Errorf("plaud token refresh transport error: %s", sanitizePlaudError(err))
	}
	raw, readErr := readBoundedBody(resp.Body, maxPlaudErrorBodyBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return PlaudTokenSet{}, fmt.Errorf("read plaud token refresh response: %w", readErr)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		oauthErrCode := parseOAuthErrorCode(raw)
		rejected := resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode == http.StatusBadRequest && oauthErrCode == "invalid_grant")
		if rejected {
			detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
			if oauthErrCode != "" {
				detail += " (" + oauthErrCode + ")"
			}
			return PlaudTokenSet{}, fmt.Errorf("%w: token refresh rejected (%s); run 'npx @plaud-ai/cli login' and re-import via 'heard plaud import-token'", ErrPlaudAuthRequired, detail)
		}
		if oauthErrCode != "" {
			return PlaudTokenSet{}, fmt.Errorf("plaud token refresh failed: HTTP %d (%s)", resp.StatusCode, oauthErrCode)
		}
		return PlaudTokenSet{}, fmt.Errorf("plaud token refresh failed: HTTP %d", resp.StatusCode)
	}

	var refreshed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(raw, &refreshed); err != nil {
		return PlaudTokenSet{}, errors.New("plaud token refresh returned invalid JSON")
	}
	refreshed.AccessToken = strings.TrimSpace(refreshed.AccessToken)
	if refreshed.AccessToken == "" {
		return PlaudTokenSet{}, errors.New("plaud token refresh response missing access_token")
	}

	updated := PlaudTokenSet{
		AccessToken:  refreshed.AccessToken,
		RefreshToken: cmp.Or(strings.TrimSpace(refreshed.RefreshToken), tok.RefreshToken),
		TokenType:    cmp.Or(strings.TrimSpace(refreshed.TokenType), tok.TokenType, "Bearer"),
		Scope:        cmp.Or(strings.TrimSpace(refreshed.Scope), tok.Scope),
		ClientID:     clientID,
		AuthMode:     mode,
	}
	if refreshed.ExpiresIn > 0 {
		updated.ExpiresAt = now.Add(time.Duration(refreshed.ExpiresIn) * time.Second).UnixMilli()
	}

	if err := a.tokenStore.Save(updated); err != nil {
		return PlaudTokenSet{}, fmt.Errorf("persist refreshed plaud token: %w", err)
	}
	return updated, nil
}

type plaudChangesRequest struct {
	Cursor string `json:"cursor,omitempty"`
	Limit  int    `json:"limit,omitzero"`
}

type plaudChangesResponse struct {
	SchemaVersion string            `json:"schema_version"`
	Nodes         []plaudChangeNode `json:"nodes"`
	Files         []plaudChangeFile `json:"files"`
	HasMore       bool              `json:"has_more"`
	NextCursor    string            `json:"next_cursor"`
	Checkpoint    string            `json:"checkpoint"`
}

type plaudChangeNode struct {
	NodeID          string         `json:"node_id"`
	Name            string         `json:"name"`
	IsDeleted       bool           `json:"is_deleted"`
	TrashInfo       jsontext.Value `json:"trash_info"`
	CreatedAt       jsontext.Value `json:"created_at"`
	CreatedAtMs     jsontext.Value `json:"created_at_ms"`
	CreatedAtShowMs jsontext.Value `json:"created_at_show_ms"`
}

type plaudChangeFile struct {
	Meta    plaudChangeFileMeta `json:"meta"`
	Objects []plaudChangeObject `json:"objects"`
}

type plaudChangeFileMeta struct {
	FileID           string         `json:"file_id"`
	NodeID           string         `json:"node_id"`
	Name             string         `json:"name"`
	FileType         string         `json:"file_type"`
	OriginalFilename string         `json:"original_filename"`
	Duration         jsontext.Value `json:"duration"`
	DurationMs       jsontext.Value `json:"duration_ms"`
	SizeBytes        jsontext.Value `json:"size_bytes"`
	StartTime        jsontext.Value `json:"start_time"`
	StartAtMs        jsontext.Value `json:"start_at_ms"`
	CreatedAt        jsontext.Value `json:"created_at"`
}

type plaudChangeObject struct {
	ObjectID       string         `json:"object_id"`
	ObjectType     string         `json:"object_type"`
	MimeType       string         `json:"mime_type"`
	ObjectSize     jsontext.Value `json:"object_size"`
	SafeScanStatus jsontext.Value `json:"safe_scan_status"`
}

type plaudListRecordingsRequest struct {
	Limit     int    `json:"limit,omitzero"`
	Cursor    string `json:"cursor,omitempty"`
	StartDate int64  `json:"start_date,omitzero"`
}

type plaudListRecordingsResponse struct {
	Recordings []plaudListedRecording `json:"recordings"`
	NextCursor string                 `json:"next_cursor"`
}

type plaudListedRecording struct {
	FileID      string         `json:"file_id"`
	Name        string         `json:"name"`
	CreatedAtMs jsontext.Value `json:"created_at_ms"`
	CreatedAt   jsontext.Value `json:"created_at"`
	StartAtMs   jsontext.Value `json:"start_at_ms"`
	StartAt     jsontext.Value `json:"start_at"`
	DurationMs  jsontext.Value `json:"duration_ms"`
}

type plaudGetRecordingRequest struct {
	FileID           string `json:"file_id"`
	IncludeDownloads bool   `json:"include_downloads,omitzero"`
}

type plaudGetRecordingResponse struct {
	Metadata struct {
		FileID           string         `json:"file_id"`
		Name             string         `json:"name"`
		FileType         string         `json:"file_type"`
		OriginalFilename string         `json:"original_filename"`
		StartAtMs        jsontext.Value `json:"start_at_ms"`
		CreatedAtMs      jsontext.Value `json:"created_at_ms"`
		DurationMs       jsontext.Value `json:"duration_ms"`
	} `json:"metadata"`
	Contents []plaudContentObject `json:"contents"`
}

type plaudContentObject struct {
	ObjectID                  string         `json:"object_id"`
	ContentType               string         `json:"content_type"`
	MimeType                  string         `json:"mime_type"`
	ObjectSize                jsontext.Value `json:"object_size"`
	SafeScanStatus            jsontext.Value `json:"safe_scan_status"`
	DownloadAvailable         bool           `json:"download_available"`
	DownloadUnavailableReason string         `json:"download_unavailable_reason"`
	DownloadURL               string         `json:"download_url"`
	DownloadExpiresAt         string         `json:"download_expires_at"`
}

var plaudAudioTypePriority = []string{"AUDIO", "ORIGINAL_AUDIO", "AUDIO_TRANSCODED"}

func selectAudioChangeObject(objs []plaudChangeObject) (plaudChangeObject, int) {
	var (
		best  plaudChangeObject
		found bool
		count int
	)
	for _, obj := range objs {
		for _, want := range plaudAudioTypePriority {
			if strings.EqualFold(strings.TrimSpace(obj.ObjectType), want) {
				count++
				break
			}
		}
	}
	for _, want := range plaudAudioTypePriority {
		for _, obj := range objs {
			if strings.EqualFold(strings.TrimSpace(obj.ObjectType), want) {
				if !found {
					best = obj
					found = true
				}
			}
		}
	}
	return best, count
}

func selectDownloadableAudio(contents []plaudContentObject) (plaudContentObject, error) {
	var matched *plaudContentObject
	for _, want := range plaudAudioTypePriority {
		for i := range contents {
			if !strings.EqualFold(strings.TrimSpace(contents[i].ContentType), want) {
				continue
			}
			if contents[i].DownloadAvailable && strings.TrimSpace(contents[i].DownloadURL) != "" {
				return contents[i], nil
			}
			if matched == nil {
				matched = &contents[i]
			}
		}
	}
	if matched != nil {
		reason := cmp.Or(strings.TrimSpace(matched.DownloadUnavailableReason), "unavailable")
		return plaudContentObject{}, fmt.Errorf("plaud audio download unavailable (%s)", reason)
	}
	return plaudContentObject{}, errors.New("plaud recording has no downloadable audio object")
}

func validatePlaudBaseURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("plaud %s must be a valid http(s) URL", field)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("plaud %s must not contain credentials, query, or fragment", field)
	}
	return nil
}

func validateDownloadURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("plaud download URL is invalid")
	}
	if u.User != nil || u.Fragment != "" {
		return errors.New("plaud download URL contains forbidden userinfo or fragment")
	}
	return nil
}

func sanitizePlaudError(err error) string {
	if err == nil {
		return ""
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Sprintf("%s request error: %s", cmp.Or(urlErr.Op, "http"), SanitizeError(urlErr.Err))
	}
	return SanitizeError(err)
}

func parsePlaudAPIError(status int, raw []byte) *plaudAPIError {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil {
		return &plaudAPIError{
			StatusCode: status,
			Code:       strings.TrimSpace(envelope.Error.Code),
			Message:    SanitizeErrorMessage(envelope.Error.Message),
		}
	}
	return &plaudAPIError{StatusCode: status}
}

func parseOAuthErrorCode(raw []byte) string {
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return ""
	}
	code := strings.TrimSpace(body.Error)
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for i := range len(code) {
		c := code[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return ""
		}
	}
	return code
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes", limit)
	}
	return data, nil
}

func normalizePlaudAuthMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "oauth2", "identity":
		return "oauth2"
	case "portal":
		return "portal"
	default:
		return ""
	}
}

func inferPlaudAuthMode(tok PlaudTokenSet, clientIDOverride string) string {
	if m := normalizePlaudAuthMode(tok.AuthMode); m != "" {
		return m
	}
	if strings.TrimSpace(clientIDOverride) != "" || strings.TrimSpace(tok.ClientID) != "" {
		return "oauth2"
	}
	if isHS256JWT(tok.AccessToken) {
		return "portal"
	}
	if strings.TrimSpace(tok.Scope) != "" {
		return "oauth2"
	}
	return "portal"
}

func isTokenExpiringSoon(tok PlaudTokenSet, now time.Time, margin time.Duration) bool {
	exp := tokenExpiryTime(tok)
	if exp.IsZero() {
		return false
	}
	return !now.Add(margin).Before(exp)
}

func tokenExpiryTime(tok PlaudTokenSet) time.Time {
	if tok.ExpiresAt > 0 {
		return time.UnixMilli(tok.ExpiresAt).UTC()
	}
	if exp, ok := jwtExpiryTime(tok.AccessToken); ok {
		return exp
	}
	return time.Time{}
}

func isJWTExpired(token string, now time.Time) bool {
	exp, ok := jwtExpiryTime(token)
	return ok && !now.Before(exp)
}

func jwtExpiryTime(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0).UTC(), true
}

func isHS256JWT(token string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	return json.Unmarshal(raw, &hdr) == nil && hdr.Alg == "HS256"
}

func inferCodecFromMIMEOrFilename(rawMIME, filename string) string {
	if rawMIME = strings.TrimSpace(rawMIME); rawMIME != "" {
		mediaType, _, err := mime.ParseMediaType(rawMIME)
		if err != nil {
			mediaType = strings.ToLower(rawMIME)
		}
		switch strings.ToLower(mediaType) {
		case "audio/mpeg", "audio/mp3":
			return "mp3"
		case "audio/mp4", "audio/m4a", "audio/x-m4a", "audio/aac":
			return "m4a"
		case "audio/wav", "audio/x-wav", "audio/wave":
			return "wav"
		case "audio/ogg", "audio/opus":
			return "ogg_opus"
		case "audio/flac", "audio/x-flac":
			return "flac"
		}
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
	case ".mp3":
		return "mp3"
	case ".m4a", ".mp4", ".aac":
		return "m4a"
	case ".wav":
		return "wav"
	case ".ogg":
		return "ogg_opus"
	case ".opus":
		return "opus"
	case ".flac":
		return "flac"
	default:
		return ""
	}
}

func isNonEmptyJSONObject(raw jsontext.Value) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 2 && trimmed[0] == '{' && string(trimmed) != "{}"
}

func parseFlexibleInt64(raw jsontext.Value) (int64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return n, true
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		if parsed, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64); err == nil {
			return parsed, true
		}
	}
	return 0, false
}

func parseFlexibleTime(raw jsontext.Value) time.Time {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return time.Time{}
	}
	if n, ok := parseFlexibleInt64(trimmed); ok && n > 0 {
		if n >= 1e12 {
			return time.UnixMilli(n).UTC()
		}
		return time.Unix(n, 0).UTC()
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return time.Time{}
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if ts, err := time.Parse(layout, s); err == nil {
			return ts.UTC()
		}
	}
	return time.Time{}
}

func firstNonZeroTime(times ...time.Time) time.Time {
	for _, ts := range times {
		if !ts.IsZero() {
			return ts
		}
	}
	return time.Time{}
}

func encodeListCursor(sinceMs, maxSeenMs int64, pageCursor string) string {
	vals := url.Values{}
	if sinceMs > 0 {
		vals.Set("since", strconv.FormatInt(sinceMs, 10))
	}
	if maxSeenMs > 0 {
		vals.Set("max", strconv.FormatInt(maxSeenMs, 10))
	}
	if pageCursor != "" {
		vals.Set("cursor", pageCursor)
	}
	return plaudListCursorPrefix + vals.Encode()
}

func decodeListCursor(raw string) (sinceMs, maxSeenMs int64, pageCursor string, err error) {
	if raw == "" {
		return 0, 0, "", nil
	}
	rest, ok := strings.CutPrefix(raw, plaudListCursorPrefix)
	if !ok {
		return 0, 0, "", errors.New("invalid plaud list cursor")
	}
	vals, err := url.ParseQuery(rest)
	if err != nil {
		return 0, 0, "", errors.New("invalid plaud list cursor encoding")
	}
	if s := vals.Get("since"); s != "" {
		if sinceMs, err = strconv.ParseInt(s, 10, 64); err != nil || sinceMs < 0 {
			return 0, 0, "", errors.New("invalid plaud list cursor since timestamp")
		}
	}
	if m := vals.Get("max"); m != "" {
		if maxSeenMs, err = strconv.ParseInt(m, 10, 64); err != nil || maxSeenMs < 0 {
			return 0, 0, "", errors.New("invalid plaud list cursor max timestamp")
		}
	}
	return sinceMs, maxSeenMs, vals.Get("cursor"), nil
}
