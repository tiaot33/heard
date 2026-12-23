package pullsync

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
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
	maxPlaudTokenResponseBytes  = 128 << 10
	MaxPlaudTokenImportBytes    = 64 << 10
	maxPlaudTokenFileBytes      = 256 << 10
	maxPlaudErrorBodyBytes      = 4 << 10
	maxPlaudDownloadRedirects   = 3
	plaudChangesCursorPrefix    = "v2chg:"
	plaudListCursorPrefix       = "v2list:"
	plaudListLookbackMs         = int64(24 * time.Hour / time.Millisecond)
	maxPlaudListSeenIDs         = 200
	plaudDetailCacheTTL         = 2 * time.Minute
	maxPlaudDetailCacheSize     = 256
	sqliteHeaderMagic           = "SQLite format 3\x00"
)

var (
	ErrPlaudAuthRequired    = errors.New("plaud authorization required")
	ErrPlaudFileTooLarge    = errors.New("plaud audio exceeds maximum size limit")
	ErrPlaudDownloadExpired = errors.New("plaud temporary download link expired or rejected")
)

type PlaudTokenValidationError struct {
	Msg string
}

func (e *PlaudTokenValidationError) Error() string { return e.Msg }

type PlaudTokenSet struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitzero"`
	Scope        string `json:"scope,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	AuthMode     string `json:"auth_mode,omitempty"`
	AccountScope string `json:"account_scope,omitempty"`
}

type PlaudTokenSummary struct {
	TokenFile       string `json:"token_file"`
	Present         bool   `json:"present"`
	Valid           bool   `json:"valid"`
	AuthMode        string `json:"auth_mode,omitempty"`
	HasRefreshToken bool   `json:"has_refresh_token"`
	HasClientID     bool   `json:"has_client_id"`
	Scope           string `json:"scope,omitempty"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	Expired         bool   `json:"expired"`
	Permissions     string `json:"permissions,omitempty"`
}

type PlaudTokenStatus struct {
	Configured      bool   `json:"configured"`
	Valid           bool   `json:"valid"`
	AuthMode        string `json:"auth_mode,omitempty"`
	HasRefreshToken bool   `json:"has_refresh_token"`
	HasClientID     bool   `json:"has_client_id"`
	ExpiresAt       string `json:"expires_at,omitempty"`
	Expired         bool   `json:"expired"`
	Permissions     string `json:"permissions,omitempty"`
	Error           string `json:"error,omitempty"`
}

func (s PlaudTokenSummary) toStatus() PlaudTokenStatus {
	if !s.Present {
		return PlaudTokenStatus{}
	}
	return PlaudTokenStatus{
		Configured:      true,
		Valid:           s.Valid,
		AuthMode:        s.AuthMode,
		HasRefreshToken: s.HasRefreshToken,
		HasClientID:     s.HasClientID,
		ExpiresAt:       s.ExpiresAt,
		Expired:         s.Expired,
		Permissions:     s.Permissions,
	}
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

func (s *PlaudTokenStore) writeLockPath() string {
	return s.path + ".lock"
}

func (s *PlaudTokenStore) refreshLockPath() string {
	return s.path + ".refresh.lock"
}

func (s *PlaudTokenStore) Load() (PlaudTokenSet, error) {
	return s.loadUnlocked()
}

func (s *PlaudTokenStore) loadUnlocked() (PlaudTokenSet, error) {
	if err := validateTokenInspectPath(s.path); err != nil {
		return PlaudTokenSet{}, err
	}
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PlaudTokenSet{}, fmt.Errorf("%w: token file not found (run 'npx @plaud-ai/cli login' and import via POST /api/v1/pullsync/plaud/token)", ErrPlaudAuthRequired)
		}
		return PlaudTokenSet{}, fmt.Errorf("stat plaud token file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return PlaudTokenSet{}, errors.New("plaud token file must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return PlaudTokenSet{}, errors.New("plaud token path must be a regular file")
	}
	if info.Size() > maxPlaudTokenFileBytes {
		return PlaudTokenSet{}, errors.New("plaud token file exceeds maximum allowed size")
	}
	if info.Mode().Perm() != 0o600 {
		if chmodErr := os.Chmod(s.path, 0o600); chmodErr != nil {
			return PlaudTokenSet{}, fmt.Errorf("tighten plaud token file permissions to 0600: %w", chmodErr)
		}
	}

	f, err := os.Open(s.path)
	if err != nil {
		return PlaudTokenSet{}, fmt.Errorf("read plaud token file: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxPlaudTokenFileBytes+1))
	_ = f.Close()
	if readErr != nil {
		return PlaudTokenSet{}, fmt.Errorf("read plaud token file: %w", readErr)
	}
	if len(raw) > maxPlaudTokenFileBytes {
		return PlaudTokenSet{}, errors.New("plaud token file exceeds maximum allowed size")
	}
	if len(raw) >= len(sqliteHeaderMagic) && string(raw[:len(sqliteHeaderMagic)]) == sqliteHeaderMagic {
		return PlaudTokenSet{}, errors.New("refusing to load SQLite database file as plaud token file")
	}
	var tok PlaudTokenSet
	if err := json.Unmarshal(raw, &tok); err != nil {
		return PlaudTokenSet{}, errors.New("parse plaud token file: invalid JSON")
	}
	tok = normalizePlaudTokenSet(tok)
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return PlaudTokenSet{}, fmt.Errorf("%w: token file contains neither access_token nor refresh_token", ErrPlaudAuthRequired)
	}
	return tok, nil
}

func (s *PlaudTokenStore) Save(tok PlaudTokenSet) error {
	if err := validateTokenWriteDestination(s.path, false); err != nil {
		return err
	}
	unlock, err := acquireTokenFileLock(context.Background(), s.writeLockPath())
	if err != nil {
		return err
	}
	defer unlock()
	return s.saveUnlockedContext(context.Background(), tok, false)
}

func (s *PlaudTokenStore) saveStrictContext(ctx context.Context, tok PlaudTokenSet) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateTokenWriteDestination(s.path, true); err != nil {
		return err
	}
	unlock, err := acquireTokenFileLock(ctx, s.writeLockPath())
	if err != nil {
		return err
	}
	defer unlock()
	return s.saveUnlockedContext(ctx, tok, true)
}

func (s *PlaudTokenStore) saveIfUnchanged(ctx context.Context, expectedOld, updated PlaudTokenSet) (PlaudTokenSet, bool, error) {
	if err := validateTokenWriteDestination(s.path, false); err != nil {
		return PlaudTokenSet{}, false, err
	}
	unlock, err := acquireTokenFileLock(ctx, s.writeLockPath())
	if err != nil {
		return PlaudTokenSet{}, false, err
	}
	defer unlock()

	if diskTok, loadErr := s.loadUnlocked(); loadErr == nil {
		if diskTok.AccessToken != expectedOld.AccessToken || diskTok.RefreshToken != expectedOld.RefreshToken {
			return diskTok, false, nil
		}
	}
	if err := s.saveUnlockedContext(ctx, updated, false); err != nil {
		return PlaudTokenSet{}, false, err
	}
	return normalizePlaudTokenSet(updated), true, nil
}

func (s *PlaudTokenStore) saveUnlockedContext(ctx context.Context, tok PlaudTokenSet, strictExisting bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tok = normalizePlaudTokenSet(tok)
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return errors.New("cannot save empty plaud token set")
	}
	if err := validateTokenWriteDestination(s.path, strictExisting); err != nil {
		return err
	}

	data, err := json.Marshal(tok, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("marshal plaud token set: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxPlaudTokenFileBytes {
		return errors.New("encoded plaud token set exceeds maximum allowed file size")
	}

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create plaud token directory: %w", err)
	}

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
	if err := ctx.Err(); err != nil {
		return err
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

func normalizePlaudTokenSet(tok PlaudTokenSet) PlaudTokenSet {
	tok.AccessToken = strings.TrimSpace(tok.AccessToken)
	tok.RefreshToken = strings.TrimSpace(tok.RefreshToken)
	tok.TokenType = cmp.Or(strings.TrimSpace(tok.TokenType), "Bearer")
	tok.Scope = strings.TrimSpace(tok.Scope)
	tok.ClientID = strings.TrimSpace(tok.ClientID)
	tok.AuthMode = normalizePlaudAuthMode(tok.AuthMode)
	tok.AccountScope = strings.TrimSpace(tok.AccountScope)
	return tok
}

func validateTokenWriteDestination(dstPath string, strictExisting bool) error {
	trimmed := strings.TrimSpace(dstPath)
	if trimmed == "" {
		return errors.New("plaud token destination must not be empty")
	}
	if hasParentDirTraversal(trimmed) {
		return errors.New("plaud token destination must not contain path traversal")
	}
	base := strings.ToLower(filepath.Base(trimmed))
	if base == "" || base == "." || base == ".." || base == "/" || base == string(filepath.Separator) {
		return errors.New("plaud token destination must be a regular file path")
	}
	if base == "heard.db" || base == "heard.db-wal" || base == "heard.db-shm" {
		return errors.New("refusing to write plaud tokens to heard database path")
	}

	info, err := os.Lstat(dstPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat plaud token destination: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("plaud token destination must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return errors.New("plaud token destination must be a regular file")
	}

	f, err := os.Open(dstPath)
	if err != nil {
		return fmt.Errorf("inspect plaud token destination: %w", err)
	}
	var hdr [16]byte
	n, _ := io.ReadFull(f, hdr[:])
	_ = f.Close()
	if n == len(sqliteHeaderMagic) && string(hdr[:]) == sqliteHeaderMagic {
		return errors.New("refusing to overwrite SQLite database file with plaud tokens")
	}

	if strictExisting && info.Size() > 0 {
		if info.Size() > maxPlaudTokenFileBytes {
			return errors.New("refusing to overwrite non-token destination file")
		}
		raw, readErr := os.ReadFile(dstPath)
		if readErr != nil {
			return fmt.Errorf("read existing token destination: %w", readErr)
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			var obj map[string]jsontext.Value
			if err := json.Unmarshal(raw, &obj); err != nil {
				return errors.New("refusing to overwrite non-JSON destination file with plaud tokens")
			}
		}
	}
	return nil
}

func hasParentDirTraversal(p string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(p), "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

func containsControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func parseAndValidatePlaudTokenJSON(raw []byte, clientIDOverride string) (PlaudTokenSet, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token payload must not be empty"}
	}
	if len(raw) > MaxPlaudTokenImportBytes {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token payload exceeds maximum allowed size"}
	}
	if trimmed[0] != '{' {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token payload must be a JSON object"}
	}

	var tok PlaudTokenSet
	if err := json.Unmarshal(trimmed, &tok, json.RejectUnknownMembers(true)); err != nil {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token payload is not valid JSON or contains unsupported fields"}
	}
	if tok.ExpiresAt < 0 {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token expires_at must be non-negative"}
	}
	if rawAuthMode := strings.TrimSpace(tok.AuthMode); rawAuthMode != "" && normalizePlaudAuthMode(rawAuthMode) == "" {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "unsupported plaud token auth_mode (expected oauth2 or portal)"}
	}
	for _, field := range []string{tok.AccessToken, tok.RefreshToken, tok.TokenType, tok.Scope, tok.ClientID} {
		if containsControlChar(field) {
			return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token fields must not contain control characters"}
		}
	}

	explicitClientID := strings.TrimSpace(clientIDOverride)
	tok = normalizePlaudTokenSet(tok)
	tok.ClientID = cmp.Or(explicitClientID, tok.ClientID)
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return PlaudTokenSet{}, &PlaudTokenValidationError{Msg: "plaud token payload contains neither access_token nor refresh_token"}
	}
	return tok, nil
}

func saveImportedPlaudToken(ctx context.Context, tok PlaudTokenSet, dstPath, explicitClientID string) (PlaudTokenSummary, error) {
	if err := ctx.Err(); err != nil {
		return PlaudTokenSummary{}, err
	}
	if tok.AuthMode == "" {
		switch {
		case isHS256JWT(tok.AccessToken):
			tok.AuthMode = "portal"
		case tok.ClientID != "" || tok.Scope != "":
			tok.AuthMode = "oauth2"
		}
	}
	tok.AccountScope = computeTokenScope(tok)

	store, err := NewPlaudTokenStore(dstPath)
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	if err := store.saveStrictContext(ctx, tok); err != nil {
		return PlaudTokenSummary{}, err
	}
	return InspectPlaudTokenFile(dstPath, time.Now().UTC(), explicitClientID)
}

func ImportPlaudTokenJSON(raw []byte, dstPath, clientIDOverride string) (PlaudTokenSummary, error) {
	return ImportPlaudTokenJSONContext(context.Background(), raw, dstPath, clientIDOverride)
}

func ImportPlaudTokenJSONContext(ctx context.Context, raw []byte, dstPath, clientIDOverride string) (PlaudTokenSummary, error) {
	if err := ctx.Err(); err != nil {
		return PlaudTokenSummary{}, err
	}
	tok, err := parseAndValidatePlaudTokenJSON(raw, clientIDOverride)
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	return saveImportedPlaudToken(ctx, tok, dstPath, strings.TrimSpace(clientIDOverride))
}

func InspectPlaudTokenStatus(path string, now time.Time, clientIDOverride string) PlaudTokenStatus {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return PlaudTokenStatus{}
	}
	summary, err := InspectPlaudTokenFile(trimmed, now, clientIDOverride)
	if err != nil {
		_, statErr := os.Lstat(trimmed)
		configured := statErr == nil || !errors.Is(statErr, os.ErrNotExist)
		return PlaudTokenStatus{
			Configured: configured,
			Valid:      false,
			Error:      SanitizeErrorWithSecrets(err, PlaudTokenSecrets(trimmed)...),
		}
	}
	return summary.toStatus()
}

func ImportPlaudTokenFile(srcPath, dstPath, clientIDOverride string) (PlaudTokenSummary, error) {
	srcPath = strings.TrimSpace(srcPath)
	if srcPath == "" {
		return PlaudTokenSummary{}, errors.New("source token file path is required")
	}
	srcInfo, err := os.Stat(srcPath)
	if err != nil {
		return PlaudTokenSummary{}, fmt.Errorf("stat source plaud token file: %w", err)
	}
	if !srcInfo.Mode().IsRegular() {
		return PlaudTokenSummary{}, errors.New("source plaud token path must be a regular file")
	}

	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return PlaudTokenSummary{}, fmt.Errorf("read source plaud token file: %w", err)
	}
	tok, err := parseAndValidatePlaudTokenJSON(raw, clientIDOverride)
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	explicitClientID := strings.TrimSpace(clientIDOverride)
	if tok.ClientID == "" && !isHS256JWT(tok.AccessToken) && tok.AuthMode != "portal" && !strings.EqualFold(filepath.Base(srcPath), "tokens.json") {
		tok.ClientID = readSiblingOAuthClientID(filepath.Dir(srcPath))
	}
	return saveImportedPlaudToken(context.Background(), tok, dstPath, explicitClientID)
}

func validateTokenInspectPath(p string) error {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return errors.New("plaud token file path must not be empty")
	}
	if hasParentDirTraversal(trimmed) {
		return errors.New("plaud token file path must not contain path traversal")
	}
	base := strings.ToLower(filepath.Base(trimmed))
	if base == "" || base == "." || base == ".." || base == "/" || base == string(filepath.Separator) {
		return errors.New("plaud token path must be a regular file path")
	}
	if base == "heard.db" || base == "heard.db-wal" || base == "heard.db-shm" {
		return errors.New("refusing to inspect heard database path as plaud token file")
	}
	return nil
}

func readPlaudTokenReadOnly(path string) (PlaudTokenSet, os.FileInfo, bool, error) {
	if err := validateTokenInspectPath(path); err != nil {
		return PlaudTokenSet{}, nil, false, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PlaudTokenSet{}, nil, false, nil
		}
		return PlaudTokenSet{}, nil, false, fmt.Errorf("stat plaud token file: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return PlaudTokenSet{}, nil, false, errors.New("plaud token file must not be a symlink")
	}
	if !info.Mode().IsRegular() {
		return PlaudTokenSet{}, nil, false, errors.New("plaud token path must be a regular file")
	}
	if info.Size() > maxPlaudTokenFileBytes {
		return PlaudTokenSet{}, nil, false, errors.New("plaud token file exceeds maximum allowed size")
	}

	f, err := os.Open(path)
	if err != nil {
		return PlaudTokenSet{}, nil, false, fmt.Errorf("read plaud token file: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, maxPlaudTokenFileBytes+1))
	_ = f.Close()
	if readErr != nil {
		return PlaudTokenSet{}, nil, false, fmt.Errorf("read plaud token file: %w", readErr)
	}
	if len(raw) > maxPlaudTokenFileBytes {
		return PlaudTokenSet{}, nil, false, errors.New("plaud token file exceeds maximum allowed size")
	}
	if len(raw) >= len(sqliteHeaderMagic) && string(raw[:len(sqliteHeaderMagic)]) == sqliteHeaderMagic {
		return PlaudTokenSet{}, nil, false, errors.New("refusing to inspect SQLite database file as plaud token file")
	}

	var tok PlaudTokenSet
	if err := json.Unmarshal(raw, &tok); err != nil {
		return PlaudTokenSet{}, nil, false, errors.New("parse plaud token file: invalid JSON")
	}
	tok = normalizePlaudTokenSet(tok)
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return PlaudTokenSet{}, nil, false, fmt.Errorf("%w: token file contains neither access_token nor refresh_token", ErrPlaudAuthRequired)
	}
	return tok, info, true, nil
}

func PlaudTokenSecrets(path string) []string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil
	}
	tok, _, present, err := readPlaudTokenReadOnly(trimmed)
	if err != nil || !present {
		return nil
	}
	var secrets []string
	if tok.AccessToken != "" {
		secrets = append(secrets, tok.AccessToken)
	}
	if tok.RefreshToken != "" {
		secrets = append(secrets, tok.RefreshToken)
	}
	return secrets
}

func InspectPlaudTokenFile(path string, now time.Time, clientIDOverride ...string) (PlaudTokenSummary, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var cidOverride string
	if len(clientIDOverride) > 0 {
		cidOverride = strings.TrimSpace(clientIDOverride[0])
	}

	trimmed := strings.TrimSpace(path)
	summary := PlaudTokenSummary{TokenFile: trimmed}
	tok, info, present, err := readPlaudTokenReadOnly(trimmed)
	if err != nil {
		return PlaudTokenSummary{}, err
	}
	if !present {
		return summary, nil
	}

	summary.Permissions = fmt.Sprintf("%04o", info.Mode().Perm())
	summary.Present = true
	summary.AuthMode = inferPlaudAuthMode(tok, cidOverride)
	summary.HasRefreshToken = tok.RefreshToken != ""
	summary.HasClientID = tok.ClientID != "" || cidOverride != ""
	summary.Scope = tok.Scope
	if exp := tokenExpiryTime(tok); !exp.IsZero() {
		summary.ExpiresAt = exp.UTC().Format(time.RFC3339)
		summary.Expired = !now.Before(exp)
	}
	accessUsable := tok.AccessToken != "" && !summary.Expired
	refreshUsable := tok.RefreshToken != "" && !isJWTExpired(tok.RefreshToken, now) && summary.HasClientID
	summary.Valid = accessUsable || refreshUsable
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
		full := filepath.Join(dir, name)
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(full)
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
	Logger             *slog.Logger
	IsSynced           func(ctx context.Context, externalID string) bool
	Now                func() time.Time
}

type plaudRefreshFlight struct {
	done    chan struct{}
	waiters int
	tok     PlaudTokenSet
	err     error
}

type cachedPlaudDownload struct {
	audioObj  plaudContentObject
	fetchedAt time.Time
}

type PlaudAdapter struct {
	apiBaseURL         string
	readAPIBaseURL     string
	refreshURL         string
	requireHTTPSDL     bool
	blockPrivateDL     bool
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
	logger             *slog.Logger
	isSynced           func(ctx context.Context, externalID string) bool
	now                func() time.Time

	refreshMu     sync.Mutex
	refreshFlight *plaudRefreshFlight

	cacheMu      sync.Mutex
	detailCache  map[string]cachedPlaudDownload
	completedIDs map[string]struct{}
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
	if maxFileBytes < 0 || maxFileBytes > DefaultPlaudMaxFileBytes {
		return nil, fmt.Errorf("plaud max file size must be between 1 and %d", DefaultPlaudMaxFileBytes)
	}
	if maxFileBytes == 0 {
		maxFileBytes = DefaultPlaudMaxFileBytes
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

	parsedRead, _ := url.Parse(readBase)
	requireHTTPSDL := parsedRead != nil && strings.EqualFold(parsedRead.Scheme, "https")
	blockPrivateDL := parsedRead != nil && !isLoopbackHost(parsedRead.Hostname())

	apiClient := cloneClientRefuseRedirects(cfg.HTTPClient)

	var downloadClient *http.Client
	switch {
	case cfg.DownloadClient != nil:
		downloadClient = cloneClientForStreaming(cfg.DownloadClient, requireHTTPSDL, blockPrivateDL)
	case cfg.HTTPClient != nil:
		downloadClient = cloneClientForStreaming(cfg.HTTPClient, requireHTTPSDL, blockPrivateDL)
	default:
		downloadClient = newStreamingDownloadClient(requireHTTPSDL, blockPrivateDL)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	return &PlaudAdapter{
		apiBaseURL:         apiBase,
		readAPIBaseURL:     readBase,
		refreshURL:         refreshURL,
		requireHTTPSDL:     requireHTTPSDL,
		blockPrivateDL:     blockPrivateDL,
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
		logger:             logger,
		isSynced:           cfg.IsSynced,
		now:                nowFn,
		detailCache:        make(map[string]cachedPlaudDownload),
		completedIDs:       make(map[string]struct{}),
	}, nil
}

func cloneClientRefuseRedirects(src *http.Client) *http.Client {
	if src == nil {
		return &http.Client{
			Timeout:       defaultPlaudAPITimeout,
			CheckRedirect: refuseAllRedirects,
		}
	}
	cloned := *src
	cloned.CheckRedirect = refuseAllRedirects
	return &cloned
}

func refuseAllRedirects(*http.Request, []*http.Request) error {
	return errors.New("plaud API redirects are not permitted")
}

func defaultStreamingDownloadClient() *http.Client {
	return newStreamingDownloadClient(true, true)
}

func newStreamingDownloadClient(requireHTTPS, blockPrivateIPs bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if blockPrivateIPs {
		dialer.Control = blockNonPublicDialAddr
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          16,
		},
		CheckRedirect: makeDownloadRedirectPolicy(requireHTTPS, blockPrivateIPs),
	}
}

func cloneClientForStreaming(src *http.Client, requireHTTPS, blockPrivateIPs bool) *http.Client {
	return &http.Client{
		Transport:     src.Transport,
		CheckRedirect: makeDownloadRedirectPolicy(requireHTTPS, blockPrivateIPs),
	}
}

func makeDownloadRedirectPolicy(requireHTTPS, blockPrivateIPs bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxPlaudDownloadRedirects {
			return errors.New("stopped after too many redirects")
		}
		if len(via) > 0 && (via[0].URL.Scheme == "https" || via[len(via)-1].URL.Scheme == "https") && req.URL.Scheme != "https" {
			return errors.New("refusing https to http redirect downgrade")
		}
		if err := validateDownloadURLWithPolicy(req.URL.String(), requireHTTPS, blockPrivateIPs); err != nil {
			return err
		}
		req.Header.Del("Authorization")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("Referer")
		req.Header.Del("Cookie")
		return nil
	}
}

func blockNonPublicDialAddr(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errors.New("invalid download target address")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || isBlockedDownloadIP(addr) {
		return errors.New("refusing download connection to non-public IP address")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.Unmap().IsLoopback()
}

func isBlockedDownloadIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		// CGNAT 100.64.0.0/10 and "this network" 0.0.0.0/8.
		if (b[0] == 100 && b[1] >= 64 && b[1] <= 127) || b[0] == 0 {
			return true
		}
	}
	return false
}

func (a *PlaudAdapter) Name() string {
	return PlaudSourceName
}

func (a *PlaudAdapter) currentTokenScope() string {
	tok, err := a.tokenStore.Load()
	if err != nil {
		return ""
	}
	return effectiveTokenScope(tok)
}

func (a *PlaudAdapter) Poll(ctx context.Context, cursor string) (PollResult, error) {
	currentScope := a.currentTokenScope()

	if strings.HasPrefix(cursor, plaudListCursorPrefix) {
		curScope, _, _, _, _, err := decodeListCursor(cursor)
		if err != nil {
			return PollResult{}, err
		}
		if curScope == "" || currentScope == "" || curScope == currentScope {
			return a.pollListRecordings(ctx, cursor, currentScope)
		}
		cursor = ""
	}

	rawCursor := cursor
	if strings.HasPrefix(cursor, plaudChangesCursorPrefix) {
		curScope, decoded, err := decodeChangesCursor(cursor)
		if err != nil {
			return PollResult{}, err
		}
		if curScope != "" && currentScope != "" && curScope != currentScope {
			rawCursor = ""
		} else {
			rawCursor = decoded
		}
	}

	var resp plaudChangesResponse
	err := a.callV2Read(ctx, "get_changes", plaudChangesRequest{
		Cursor: rawCursor,
		Limit:  a.pageLimit,
	}, &resp)
	if err != nil {
		if apiErr, ok := errors.AsType[*plaudAPIError](err); ok {
			if apiErr.StatusCode == http.StatusNotImplemented || apiErr.Code == "UNSUPPORTED" {
				return a.pollListRecordings(ctx, "", currentScope)
			}
			if rawCursor != "" && apiErr.StatusCode == http.StatusBadRequest && apiErr.Code == "INVALID_CURSOR" {
				a.logger.Warn("plaud get_changes cursor rejected; restarting from baseline")
				rawCursor = ""
				resp = plaudChangesResponse{}
				if retryErr := a.callV2Read(ctx, "get_changes", plaudChangesRequest{Limit: a.pageLimit}, &resp); retryErr != nil {
					if retryAPI, ok := errors.AsType[*plaudAPIError](retryErr); ok && (retryAPI.StatusCode == http.StatusNotImplemented || retryAPI.Code == "UNSUPPORTED") {
						return a.pollListRecordings(ctx, "", currentScope)
					}
					return PollResult{}, retryErr
				}
				err = nil
			}
		}
		if err != nil {
			return PollResult{}, err
		}
	}

	if currentScope == "" {
		currentScope = a.currentTokenScope()
	}

	rawNext := cmp.Or(strings.TrimSpace(resp.NextCursor), strings.TrimSpace(resp.Checkpoint))
	if resp.HasMore {
		if rawNext == "" {
			return PollResult{}, errors.New("plaud get_changes returned has_more=true without next_cursor")
		}
		if rawNext == rawCursor {
			return PollResult{}, errors.New("plaud get_changes returned non-advancing cursor with has_more=true")
		}
	}
	var nextCursor string
	if rawNext != "" {
		nextCursor = encodeChangesCursor(currentScope, rawNext)
	}

	nodesByID := make(map[string]plaudChangeNode, len(resp.Nodes))
	for _, n := range resp.Nodes {
		if id := strings.TrimSpace(n.NodeID); id != "" {
			nodesByID[id] = n
		}
	}

	items := make([]PulledRecording, 0, len(resp.Files))
	for _, f := range resp.Files {
		rec, hasExplicitStart, include, err := a.mapChangeFileToRecording(f, nodesByID)
		if err != nil {
			return PollResult{}, err
		}
		if !include {
			continue
		}
		if !a.isAlreadySynced(ctx, rec.ExternalID) {
			skip, err := a.resolveRecordingDetail(ctx, &rec, hasExplicitStart)
			if err != nil {
				return PollResult{}, err
			}
			if skip {
				continue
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

func (a *PlaudAdapter) pollListRecordings(ctx context.Context, cursor, currentScope string) (PollResult, error) {
	_, sinceMs, maxSeenMs, pageCursor, prevSeen, err := decodeListCursor(cursor)
	if err != nil {
		return PollResult{}, err
	}

	var queryStartDate int64
	if sinceMs > 0 {
		queryStartDate = max(int64(1), sinceMs-plaudListLookbackMs)
	}

	var resp plaudListRecordingsResponse
	err = a.callV2Read(ctx, "list_recordings", plaudListRecordingsRequest{
		Limit:     a.pageLimit,
		Cursor:    pageCursor,
		StartDate: queryStartDate,
	}, &resp)
	if err != nil {
		if apiErr, ok := errors.AsType[*plaudAPIError](err); ok && pageCursor != "" && apiErr.StatusCode == http.StatusBadRequest && apiErr.Code == "INVALID_CURSOR" {
			a.logger.Warn("plaud list_recordings cursor rejected; restarting page scan")
			pageCursor = ""
			resp = plaudListRecordingsResponse{}
			if retryErr := a.callV2Read(ctx, "list_recordings", plaudListRecordingsRequest{
				Limit:     a.pageLimit,
				StartDate: queryStartDate,
			}, &resp); retryErr != nil {
				return PollResult{}, retryErr
			}
		} else {
			return PollResult{}, err
		}
	}

	if currentScope == "" {
		currentScope = a.currentTokenScope()
	}

	prevSeenSet := make(map[string]struct{}, len(prevSeen))
	for _, id := range prevSeen {
		prevSeenSet[id] = struct{}{}
	}
	mergedSeen := append([]string(nil), prevSeen...)
	addSeen := func(id string) {
		if _, exists := prevSeenSet[id]; exists {
			return
		}
		prevSeenSet[id] = struct{}{}
		mergedSeen = append(mergedSeen, id)
	}

	items := make([]PulledRecording, 0, len(resp.Recordings))
	for _, r := range resp.Recordings {
		fileID := strings.TrimSpace(r.FileID)
		if fileID == "" {
			return PollResult{}, errors.New("plaud list_recordings returned recording entry with empty file_id")
		}

		explicitStart := firstNonZeroTime(
			parseMillisTime(r.StartAtMs),
			parseFlexibleTime(r.StartAt),
		)
		createdAt := firstNonZeroTime(
			parseMillisTime(r.CreatedAtMs),
			parseFlexibleTime(r.CreatedAt),
		)
		startedAt := firstNonZeroTime(explicitStart, createdAt)

		// Advance list watermark deterministically using creation time so record order
		// or skewed device start_at_ms cannot skip later uploads.
		wmTime := firstNonZeroTime(createdAt, explicitStart)
		if !wmTime.IsZero() && wmTime.UnixMilli() > maxSeenMs {
			maxSeenMs = wmTime.UnixMilli()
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

		_, seenBefore := prevSeenSet[fileID]
		if !seenBefore && !a.isAlreadySynced(ctx, fileID) {
			skip, err := a.resolveRecordingDetail(ctx, &rec, !explicitStart.IsZero())
			if err != nil {
				return PollResult{}, err
			}
			if skip {
				addSeen(fileID)
				continue
			}
		}
		addSeen(fileID)
		items = append(items, rec)
	}

	if len(mergedSeen) > maxPlaudListSeenIDs {
		mergedSeen = mergedSeen[len(mergedSeen)-maxPlaudListSeenIDs:]
	}

	rawNext := strings.TrimSpace(resp.NextCursor)
	if rawNext != "" {
		nextCur := encodeListCursor(currentScope, sinceMs, max(sinceMs, maxSeenMs), rawNext, mergedSeen)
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
		NextCursor: encodeListCursor(currentScope, nextSince, 0, "", mergedSeen),
		HasMore:    false,
	}, nil
}

func (a *PlaudAdapter) mapChangeFileToRecording(f plaudChangeFile, nodesByID map[string]plaudChangeNode) (PulledRecording, bool, bool, error) {
	node, hasNode := nodesByID[strings.TrimSpace(f.Meta.NodeID)]
	if hasNode {
		if node.IsDeleted || isNonEmptyJSONObject(node.TrashInfo) {
			return PulledRecording{}, false, false, nil
		}
		if ft, ok := parseFlexibleInt64(node.SystemFolderType); ok && ft == 4 {
			return PulledRecording{}, false, false, nil
		}
	}

	audioObj, audioCount, allKnownOversized := inspectAudioChangeObjects(f.Objects, a.maxFileBytes)
	hasAudioObj := audioCount > 0
	fileType := strings.ToUpper(strings.TrimSpace(f.Meta.FileType))
	if !hasAudioObj {
		if fileType != "" && fileType != "REC" {
			return PulledRecording{}, false, false, nil
		}
		if fileType == "" && len(f.Objects) > 0 {
			return PulledRecording{}, false, false, nil
		}
	}

	fileID := strings.TrimSpace(f.Meta.FileID)
	if fileID == "" {
		return PulledRecording{}, false, false, errors.New("plaud get_changes returned recording entry with empty file_id")
	}

	if allKnownOversized {
		a.logger.Warn("skipping oversized plaud recording from change metadata",
			"file_id", safeLogIdentifier(fileID),
			"max_upload_bytes", a.maxFileBytes,
		)
		return PulledRecording{}, false, false, nil
	}

	explicitStart := firstNonZeroTime(
		parseFlexibleTime(f.Meta.StartTime),
		parseMillisTime(f.Meta.StartAtMs),
	)
	startedAt := firstNonZeroTime(
		explicitStart,
		parseFlexibleTime(f.Meta.CreatedAt),
		parseMillisTime(node.CreatedAtShowMs),
		parseMillisTime(node.CreatedAtMs),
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
	origName = alignFilenameToCodec(fileID, origName, codec)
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
	}, !explicitStart.IsZero(), true, nil
}

func (a *PlaudAdapter) fetchRecordingDetail(ctx context.Context, fileID string) (plaudGetRecordingResponse, error) {
	var detail plaudGetRecordingResponse
	if err := a.callV2Read(ctx, "get_recording", plaudGetRecordingRequest{
		FileID:           fileID,
		IncludeDownloads: true,
	}, &detail); err != nil {
		return plaudGetRecordingResponse{}, err
	}
	if respID := strings.TrimSpace(detail.Metadata.FileID); respID != "" && respID != fileID {
		return plaudGetRecordingResponse{}, fmt.Errorf("plaud get_recording returned mismatched file_id %q for requested %q", safeLogIdentifier(respID), safeLogIdentifier(fileID))
	}
	return detail, nil
}

func (a *PlaudAdapter) resolveRecordingDetail(ctx context.Context, rec *PulledRecording, hasExplicitStart bool) (skip bool, err error) {
	detail, err := a.fetchRecordingDetail(ctx, rec.ExternalID)
	if err != nil {
		if apiErr, ok := errors.AsType[*plaudAPIError](err); ok && (apiErr.StatusCode == http.StatusNotFound || apiErr.Code == "NOT_FOUND") {
			a.logger.Warn("skipping deleted or inaccessible plaud recording (404)", "file_id", safeLogIdentifier(rec.ExternalID))
			return true, nil
		}
		return false, fmt.Errorf("fetch recording metadata: %w", err)
	}

	audioObj, err := selectDownloadableAudioWithinLimit(detail.Contents, a.maxFileBytes)
	if err != nil {
		if errors.Is(err, ErrPlaudFileTooLarge) {
			a.logger.Warn("skipping oversized plaud recording",
				"file_id", safeLogIdentifier(rec.ExternalID),
				"max_upload_bytes", a.maxFileBytes,
				"err", SanitizeError(err),
			)
			return true, nil
		}
		return false, err
	}

	if rec.TitleHint == "" {
		rec.TitleHint = strings.TrimSpace(detail.Metadata.Name)
	}
	if detailStart := parseMillisTime(detail.Metadata.StartAtMs); !detailStart.IsZero() && !hasExplicitStart {
		rec.StartedAt = detailStart
		rec.EndedAt = nil
	} else if rec.StartedAt.IsZero() {
		rec.StartedAt = firstNonZeroTime(
			parseMillisTime(detail.Metadata.StartAtMs),
			parseMillisTime(detail.Metadata.CreatedAtMs),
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

	metaOrigName := strings.TrimSpace(detail.Metadata.OriginalFilename)
	urlPathName := downloadURLPathFilename(audioObj.DownloadURL)
	actualCodec := cmp.Or(
		inferCodecFromMIMEOrFilename(audioObj.MimeType, ""),
		inferCodecFromMIMEOrFilename("", metaOrigName),
		inferCodecFromMIMEOrFilename("", urlPathName),
		rec.Codec,
		inferCodecFromMIMEOrFilename("", rec.OriginalFilename),
	)
	rec.Codec = actualCodec
	rec.OriginalFilename = alignFilenameToCodec(rec.ExternalID, cmp.Or(metaOrigName, rec.OriginalFilename), actualCodec)

	if sz, ok := parseFlexibleInt64(audioObj.ObjectSize); ok && sz > 0 {
		rec.ExpectedBytes = new(sz)
	} else {
		rec.ExpectedBytes = nil
	}

	a.putCachedDownload(rec.ExternalID, audioObj)
	return false, nil
}

func (a *PlaudAdapter) openRecordingAudio(ctx context.Context, fileID string) (io.ReadCloser, error) {
	var lastExpiredStatus int
	for attempt := range a.maxDownloadRetries + 1 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var (
			audioObj plaudContentObject
			ok       bool
		)
		if attempt == 0 {
			audioObj, ok = a.popCachedDownload(fileID)
		}
		if !ok {
			detail, err := a.fetchRecordingDetail(ctx, fileID)
			if err != nil {
				return nil, fmt.Errorf("fetch recording download link: %w", err)
			}
			audioObj, err = selectDownloadableAudioWithinLimit(detail.Contents, a.maxFileBytes)
			if err != nil {
				return nil, err
			}
		}

		objSize, hasObjSize := parseFlexibleInt64(audioObj.ObjectSize)
		if hasObjSize && objSize > a.maxFileBytes {
			return nil, fmt.Errorf("%w: reported object_size %d exceeds %d bytes", ErrPlaudFileTooLarge, objSize, a.maxFileBytes)
		}
		if err := validateDownloadURLWithPolicy(audioObj.DownloadURL, a.requireHTTPSDL, a.blockPrivateDL); err != nil {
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

		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			return nil, fmt.Errorf("download plaud audio failed: HTTP %d", resp.StatusCode)
		}
		if strings.TrimSpace(resp.Header.Get("Content-Range")) != "" {
			_ = resp.Body.Close()
			return nil, errors.New("download plaud audio rejected unexpected Content-Range header")
		}
		if resp.ContentLength > a.maxFileBytes {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("%w: content-length %d exceeds %d bytes", ErrPlaudFileTooLarge, resp.ContentLength, a.maxFileBytes)
		}
		if hasObjSize && objSize > 0 && resp.ContentLength >= 0 && resp.ContentLength != objSize {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("download plaud audio size mismatch: content-length %d != object_size %d", resp.ContentLength, objSize)
		}

		var expectedObjSize int64
		if hasObjSize && objSize > 0 {
			expectedObjSize = objSize
		}
		return &limitedAudioReadCloser{
			rc:                 resp.Body,
			limit:              a.maxFileBytes,
			expectedObjSize:    expectedObjSize,
			expectedContentLen: resp.ContentLength,
			onComplete: func() {
				a.markCompleted(fileID)
			},
		}, nil
	}

	return nil, fmt.Errorf("%w: HTTP %d", ErrPlaudDownloadExpired, lastExpiredStatus)
}

func (a *PlaudAdapter) putCachedDownload(fileID string, audioObj plaudContentObject) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if len(a.detailCache) >= maxPlaudDetailCacheSize {
		clear(a.detailCache)
	}
	a.detailCache[fileID] = cachedPlaudDownload{
		audioObj:  audioObj,
		fetchedAt: a.now().UTC(),
	}
}

func (a *PlaudAdapter) popCachedDownload(fileID string) (plaudContentObject, bool) {
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	entry, ok := a.detailCache[fileID]
	if !ok {
		return plaudContentObject{}, false
	}
	delete(a.detailCache, fileID)
	if a.now().UTC().Sub(entry.fetchedAt) > plaudDetailCacheTTL {
		return plaudContentObject{}, false
	}
	return entry.audioObj, true
}

func (a *PlaudAdapter) markCompleted(fileID string) {
	if a.isSynced != nil {
		return
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if len(a.completedIDs) >= maxPlaudDetailCacheSize*4 {
		clear(a.completedIDs)
	}
	a.completedIDs[fileID] = struct{}{}
}

func (a *PlaudAdapter) isAlreadySynced(ctx context.Context, fileID string) bool {
	if a.isSynced != nil {
		return a.isSynced(ctx, fileID)
	}
	a.cacheMu.Lock()
	_, ok := a.completedIDs[fileID]
	a.cacheMu.Unlock()
	return ok
}

type limitedAudioReadCloser struct {
	rc                 io.ReadCloser
	read               int64
	limit              int64
	expectedObjSize    int64
	expectedContentLen int64
	onComplete         func()
	completed          bool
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
	if errors.Is(err, io.EOF) {
		if l.expectedObjSize > 0 && l.read != l.expectedObjSize {
			return n, fmt.Errorf("plaud audio size mismatch: read %d bytes, expected object_size %d", l.read, l.expectedObjSize)
		}
		if l.expectedContentLen >= 0 && l.read != l.expectedContentLen {
			return n, fmt.Errorf("plaud audio size mismatch: read %d bytes, expected content-length %d", l.read, l.expectedContentLen)
		}
		if !l.completed && l.onComplete != nil {
			l.completed = true
			l.onComplete()
		}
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
			return fmt.Errorf("build plaud %s request: %s", operation, sanitizePlaudError(err, token, a.clientSecret))
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := a.apiClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("plaud %s request failed: %s", operation, sanitizePlaudError(err, token, a.clientSecret))
		}

		if resp.StatusCode == http.StatusUnauthorized {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxPlaudErrorBodyBytes))
			_ = resp.Body.Close()
			if attempt == 0 {
				failedToken = token
				continue
			}
			return fmt.Errorf("%w: plaud %s returned HTTP 401 after token refresh", ErrPlaudAuthRequired, operation)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPlaudErrorBodyBytes))
			_ = resp.Body.Close()
			apiErr := parsePlaudAPIError(resp.StatusCode, raw, token, a.clientSecret)
			if apiErr.Code == "AUTH_REQUIRED" {
				if attempt == 0 {
					failedToken = token
					continue
				}
				return fmt.Errorf("%w: %s", ErrPlaudAuthRequired, apiErr.Error())
			}
			return apiErr
		}

		raw, readErr := readBoundedBody(resp.Body, maxPlaudAPIResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return fmt.Errorf("read plaud %s response: %w", operation, readErr)
		}

		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("decode plaud %s JSON response: %w", operation, err)
		}
		return nil
	}

	return fmt.Errorf("%w: plaud %s unauthorized", ErrPlaudAuthRequired, operation)
}

func (a *PlaudAdapter) getAccessToken(ctx context.Context, failedToken string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	tok, err := a.tokenStore.Load()
	if err != nil {
		return "", err
	}

	now := a.now().UTC()
	if !a.tokenNeedsRefresh(tok, now, failedToken) {
		return tok.AccessToken, nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		a.refreshMu.Lock()
		if f := a.refreshFlight; f != nil {
			f.waiters++
			a.refreshMu.Unlock()
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-f.done:
				if f.err != nil {
					if ctx.Err() == nil && (errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded)) {
						continue
					}
					return "", f.err
				}
				return f.tok.AccessToken, nil
			}
		}
		f := &plaudRefreshFlight{done: make(chan struct{})}
		a.refreshFlight = f
		a.refreshMu.Unlock()

		refreshedTok, refreshErr := a.refreshAccessToken(ctx, failedToken)
		f.tok = refreshedTok
		f.err = refreshErr

		a.refreshMu.Lock()
		a.refreshFlight = nil
		a.refreshMu.Unlock()
		close(f.done)

		if refreshErr != nil {
			return "", refreshErr
		}
		return refreshedTok.AccessToken, nil
	}
}

func (a *PlaudAdapter) tokenNeedsRefresh(tok PlaudTokenSet, now time.Time, failedToken string) bool {
	if tok.AccessToken == "" {
		return true
	}
	if failedToken != "" && tok.AccessToken == failedToken {
		return true
	}
	if tok.RefreshToken == "" {
		return isTokenExpired(tok, now)
	}
	return isTokenExpiringSoon(tok, now, a.refreshMargin)
}

func (a *PlaudAdapter) refreshAccessToken(ctx context.Context, failedToken string) (PlaudTokenSet, error) {
	if err := validateTokenWriteDestination(a.tokenStore.Path(), false); err != nil {
		return PlaudTokenSet{}, err
	}
	unlock, err := acquireTokenFileLock(ctx, a.tokenStore.refreshLockPath())
	if err != nil {
		return PlaudTokenSet{}, err
	}
	defer unlock()

	tok, err := a.tokenStore.Load()
	if err != nil {
		return PlaudTokenSet{}, err
	}

	now := a.now().UTC()
	if !a.tokenNeedsRefresh(tok, now, failedToken) {
		return tok, nil
	}

	if tok.RefreshToken == "" {
		return PlaudTokenSet{}, fmt.Errorf("%w: access token expired and no refresh_token is stored; run 'npx @plaud-ai/cli login' and re-import via POST /api/v1/pullsync/plaud/token", ErrPlaudAuthRequired)
	}
	if isJWTExpired(tok.RefreshToken, now) {
		return PlaudTokenSet{}, fmt.Errorf("%w: refresh_token has expired; run 'npx @plaud-ai/cli login' and re-import via POST /api/v1/pullsync/plaud/token", ErrPlaudAuthRequired)
	}

	updated, err := a.refreshTokenHTTP(ctx, tok, now)
	if err != nil {
		return PlaudTokenSet{}, err
	}

	finalTok, _, err := a.tokenStore.saveIfUnchanged(ctx, tok, updated)
	if err != nil {
		return PlaudTokenSet{}, fmt.Errorf("persist refreshed plaud token: %s", sanitizePlaudError(err, tok.AccessToken, tok.RefreshToken, updated.AccessToken, updated.RefreshToken, a.clientSecret))
	}
	return finalTok, nil
}

func (a *PlaudAdapter) refreshTokenHTTP(ctx context.Context, tok PlaudTokenSet, now time.Time) (PlaudTokenSet, error) {
	mode := cmp.Or(a.authMode, inferPlaudAuthMode(tok, a.clientID))
	clientID := cmp.Or(a.clientID, tok.ClientID)
	secrets := []string{tok.AccessToken, tok.RefreshToken, a.clientSecret}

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
		return PlaudTokenSet{}, fmt.Errorf("build plaud token refresh request: %s", sanitizePlaudError(err, secrets...))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := a.apiClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return PlaudTokenSet{}, ctx.Err()
		}
		return PlaudTokenSet{}, fmt.Errorf("plaud token refresh transport error: %s", sanitizePlaudError(err, secrets...))
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxPlaudErrorBodyBytes))
		_ = resp.Body.Close()
		rawOAuthErrCode := parseOAuthErrorCode(raw)
		oauthErrCode := SanitizeMessageWithSecrets(rawOAuthErrCode, secrets...)
		rejected := resp.StatusCode == http.StatusUnauthorized ||
			resp.StatusCode == http.StatusForbidden ||
			(resp.StatusCode == http.StatusBadRequest && rawOAuthErrCode == "invalid_grant")
		if rejected {
			detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
			if oauthErrCode != "" {
				detail += " (" + oauthErrCode + ")"
			}
			return PlaudTokenSet{}, fmt.Errorf("%w: token refresh rejected (%s); run 'npx @plaud-ai/cli login' and re-import via POST /api/v1/pullsync/plaud/token", ErrPlaudAuthRequired, detail)
		}
		if oauthErrCode != "" {
			return PlaudTokenSet{}, fmt.Errorf("plaud token refresh failed: HTTP %d (%s)", resp.StatusCode, oauthErrCode)
		}
		return PlaudTokenSet{}, fmt.Errorf("plaud token refresh failed: HTTP %d", resp.StatusCode)
	}

	raw, readErr := readBoundedBody(resp.Body, maxPlaudTokenResponseBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return PlaudTokenSet{}, fmt.Errorf("read plaud token refresh response: %s", sanitizePlaudError(readErr, secrets...))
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

	accountScope := effectiveTokenScope(tok)
	if sub, ok := jwtSubject(refreshed.AccessToken); ok {
		accountScope = hashScope("sub:" + sub)
	}

	updated := PlaudTokenSet{
		AccessToken:  refreshed.AccessToken,
		RefreshToken: cmp.Or(strings.TrimSpace(refreshed.RefreshToken), tok.RefreshToken),
		TokenType:    cmp.Or(strings.TrimSpace(refreshed.TokenType), tok.TokenType, "Bearer"),
		Scope:        cmp.Or(strings.TrimSpace(refreshed.Scope), tok.Scope),
		ClientID:     clientID,
		AuthMode:     mode,
		AccountScope: accountScope,
	}
	if refreshed.ExpiresIn > 0 {
		updated.ExpiresAt = now.Add(time.Duration(refreshed.ExpiresIn) * time.Second).UnixMilli()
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
	NodeID           string         `json:"node_id"`
	Name             string         `json:"name"`
	IsDeleted        bool           `json:"is_deleted"`
	TrashInfo        jsontext.Value `json:"trash_info"`
	SystemFolderType jsontext.Value `json:"system_folder_type"`
	CreatedAt        jsontext.Value `json:"created_at"`
	CreatedAtMs      jsontext.Value `json:"created_at_ms"`
	CreatedAtShowMs  jsontext.Value `json:"created_at_show_ms"`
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

func inspectAudioChangeObjects(objs []plaudChangeObject, maxFileBytes int64) (best plaudChangeObject, count int, allKnownOversized bool) {
	var (
		found        bool
		oversizedCnt int
	)
	for _, obj := range objs {
		for _, want := range plaudAudioTypePriority {
			if strings.EqualFold(strings.TrimSpace(obj.ObjectType), want) {
				count++
				if sz, ok := parseFlexibleInt64(obj.ObjectSize); ok && sz > maxFileBytes {
					oversizedCnt++
				}
				break
			}
		}
	}
	for _, want := range plaudAudioTypePriority {
		for _, obj := range objs {
			if strings.EqualFold(strings.TrimSpace(obj.ObjectType), want) && !found {
				best = obj
				found = true
			}
		}
	}
	return best, count, count > 0 && oversizedCnt == count
}

func selectDownloadableAudioWithinLimit(contents []plaudContentObject, maxFileBytes int64) (plaudContentObject, error) {
	var (
		matched      *plaudContentObject
		oversizedObj *plaudContentObject
		oversizedSz  int64
	)
	for _, want := range plaudAudioTypePriority {
		for i := range contents {
			if !strings.EqualFold(strings.TrimSpace(contents[i].ContentType), want) {
				continue
			}
			if contents[i].DownloadAvailable && strings.TrimSpace(contents[i].DownloadURL) != "" {
				if sz, ok := parseFlexibleInt64(contents[i].ObjectSize); ok && sz > maxFileBytes {
					if oversizedObj == nil {
						oversizedObj = &contents[i]
						oversizedSz = sz
					}
					continue
				}
				return contents[i], nil
			}
			if matched == nil {
				matched = &contents[i]
			}
		}
	}
	if oversizedObj != nil {
		return plaudContentObject{}, fmt.Errorf("%w: reported object_size %d exceeds %d bytes", ErrPlaudFileTooLarge, oversizedSz, maxFileBytes)
	}
	if matched != nil {
		reason := cmp.Or(strings.TrimSpace(matched.DownloadUnavailableReason), "unavailable")
		return plaudContentObject{}, fmt.Errorf("plaud audio download unavailable (%s)", reason)
	}
	return plaudContentObject{}, errors.New("plaud recording has no downloadable audio object")
}

func validatePlaudBaseURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("plaud %s must be a valid http(s) URL", field)
	}
	if strings.TrimSpace(u.Hostname()) == "" || strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("plaud %s must contain a valid hostname", field)
	}
	if portStr := u.Port(); portStr != "" {
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return fmt.Errorf("plaud %s must have a valid port between 1 and 65535", field)
		}
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("plaud %s must not contain credentials, query, or fragment", field)
	}
	return nil
}

func validateDownloadURLWithPolicy(raw string, requireHTTPS, blockPrivateIPs bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Hostname()) == "" {
		return errors.New("plaud download URL is invalid")
	}
	if requireHTTPS && u.Scheme != "https" {
		return errors.New("plaud download URL must use https")
	}
	if u.User != nil || u.Fragment != "" {
		return errors.New("plaud download URL contains forbidden userinfo or fragment")
	}
	if blockPrivateIPs {
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if host == "localhost" || strings.HasSuffix(host, ".localhost") {
			return errors.New("plaud download URL must not target localhost")
		}
		if addr, err := netip.ParseAddr(host); err == nil && isBlockedDownloadIP(addr) {
			return errors.New("plaud download URL must not target private or loopback IP address")
		}
	}
	return nil
}

func redactPlaudSecrets(msg string, secrets ...string) string {
	s := msg
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if secret == "" {
			continue
		}
		if len(secret) >= 4 {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
			if esc := url.QueryEscape(secret); esc != secret {
				s = strings.ReplaceAll(s, esc, "[REDACTED]")
			}
			continue
		}
		s = replaceStandaloneToken(s, secret, "[REDACTED]")
	}
	return SanitizeErrorMessage(s)
}

func replaceStandaloneToken(s, needle, repl string) string {
	if needle == "" || !strings.Contains(s, needle) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		idx := strings.Index(s[i:], needle)
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		start := i + idx
		end := start + len(needle)
		leftOK := start == 0 || !isTokenByte(s[start-1])
		rightOK := end == len(s) || !isTokenByte(s[end])
		b.WriteString(s[i:start])
		if leftOK && rightOK {
			b.WriteString(repl)
		} else {
			b.WriteString(needle)
		}
		i = end
	}
	return b.String()
}

func isTokenByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
}

func sanitizePlaudError(err error, secrets ...string) string {
	if err == nil {
		return ""
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Sprintf("%s request error: %s", cmp.Or(urlErr.Op, "http"), redactPlaudSecrets(urlErr.Err.Error(), secrets...))
	}
	return redactPlaudSecrets(err.Error(), secrets...)
}

func parsePlaudAPIError(status int, raw []byte, secrets ...string) *plaudAPIError {
	var envelope struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil {
		return &plaudAPIError{
			StatusCode: status,
			Code:       sanitizePlaudErrorCode(envelope.Error.Code, secrets...),
			Message:    redactPlaudSecrets(envelope.Error.Message, secrets...),
		}
	}
	code := extractJSONStringField(raw, "code")
	return &plaudAPIError{
		StatusCode: status,
		Code:       sanitizePlaudErrorCode(code, secrets...),
	}
}

func sanitizePlaudErrorCode(raw string, secrets ...string) string {
	code := strings.TrimSpace(raw)
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for _, secret := range secrets {
		if secret != "" && len(secret) >= 4 && strings.Contains(code, secret) {
			return ""
		}
	}
	for i := range len(code) {
		c := code[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return ""
		}
	}
	return code
}

func parseOAuthErrorCode(raw []byte) string {
	var body struct {
		Error string `json:"error"`
	}
	var code string
	if err := json.Unmarshal(raw, &body); err == nil {
		code = strings.TrimSpace(body.Error)
	} else {
		code = strings.TrimSpace(extractJSONStringField(raw, "error"))
	}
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

// extractJSONStringField scans a possibly-truncated JSON object for a top-level or nested string field.
func extractJSONStringField(raw []byte, targetKey string) string {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return ""
		}
		if tok.Kind() == '"' && tok.String() == targetKey {
			valTok, err := dec.ReadToken()
			if err != nil {
				return ""
			}
			if valTok.Kind() == '"' {
				return valTok.String()
			}
		}
	}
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
	if isHS256JWT(tok.AccessToken) {
		return "portal"
	}
	if strings.TrimSpace(clientIDOverride) != "" || strings.TrimSpace(tok.ClientID) != "" {
		return "oauth2"
	}
	if strings.TrimSpace(tok.Scope) != "" {
		return "oauth2"
	}
	return "portal"
}

func isTokenExpired(tok PlaudTokenSet, now time.Time) bool {
	exp := tokenExpiryTime(tok)
	if exp.IsZero() {
		return false
	}
	return !now.Before(exp)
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

func jwtSubject(token string) (string, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[1] == "" {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", false
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil || strings.TrimSpace(claims.Sub) == "" {
		return "", false
	}
	return strings.TrimSpace(claims.Sub), true
}

func effectiveTokenScope(tok PlaudTokenSet) string {
	if tok.AccountScope != "" {
		return tok.AccountScope
	}
	return computeTokenScope(tok)
}

func computeTokenScope(tok PlaudTokenSet) string {
	if sub, ok := jwtSubject(tok.AccessToken); ok {
		return hashScope("sub:" + sub)
	}
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return ""
	}
	return hashScope("tok:" + tok.AccessToken + "\x00" + tok.RefreshToken)
}

func hashScope(material string) string {
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:6])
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

func downloadURLPathFilename(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	base := path.Base(u.Path)
	if base == "." || base == "/" {
		return ""
	}
	return base
}

func alignFilenameToCodec(fileID, origName, codec string) string {
	origName = strings.TrimSpace(origName)
	ext, hasExt := codecExtensions[codec]
	if origName == "" {
		if hasExt {
			return safeLogIdentifier(fileID) + ext
		}
		return ""
	}
	if !hasExt {
		return origName
	}
	curExt := strings.ToLower(filepath.Ext(origName))
	if curExt == "" {
		return origName + ext
	}
	if inferCodecFromMIMEOrFilename("", origName) == codec {
		return origName
	}
	stem := strings.TrimSuffix(origName, filepath.Ext(origName))
	if stem == "" {
		stem = safeLogIdentifier(fileID)
	}
	return stem + ext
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
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var m map[string]jsontext.Value
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return false
	}
	return len(m) > 0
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

func parseMillisTime(raw jsontext.Value) time.Time {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return time.Time{}
	}
	if n, ok := parseFlexibleInt64(trimmed); ok && n > 0 {
		return time.UnixMilli(n).UTC()
	}
	return parseTimeString(trimmed)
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
	return parseTimeString(trimmed)
}

func parseTimeString(trimmed []byte) time.Time {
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

func encodeChangesCursor(scope, rawCursor string) string {
	vals := url.Values{}
	if scope != "" {
		vals.Set("s", scope)
	}
	if rawCursor != "" {
		vals.Set("c", rawCursor)
	}
	return plaudChangesCursorPrefix + vals.Encode()
}

func decodeChangesCursor(encoded string) (scope, rawCursor string, err error) {
	rest, ok := strings.CutPrefix(encoded, plaudChangesCursorPrefix)
	if !ok {
		return "", "", errors.New("invalid plaud changes cursor")
	}
	vals, err := url.ParseQuery(rest)
	if err != nil {
		return "", "", errors.New("invalid plaud changes cursor encoding")
	}
	return vals.Get("s"), vals.Get("c"), nil
}

func encodeListCursor(scope string, sinceMs, maxSeenMs int64, pageCursor string, seenIDs []string) string {
	vals := url.Values{}
	if scope != "" {
		vals.Set("s", scope)
	}
	if sinceMs > 0 {
		vals.Set("since", strconv.FormatInt(sinceMs, 10))
	}
	if maxSeenMs > 0 {
		vals.Set("max", strconv.FormatInt(maxSeenMs, 10))
	}
	if pageCursor != "" {
		vals.Set("cursor", pageCursor)
	}
	for _, id := range seenIDs {
		if id != "" {
			vals.Add("id", id)
		}
	}
	return plaudListCursorPrefix + vals.Encode()
}

func decodeListCursor(raw string) (scope string, sinceMs, maxSeenMs int64, pageCursor string, seenIDs []string, err error) {
	if raw == "" {
		return "", 0, 0, "", nil, nil
	}
	rest, ok := strings.CutPrefix(raw, plaudListCursorPrefix)
	if !ok {
		return "", 0, 0, "", nil, errors.New("invalid plaud list cursor")
	}
	vals, err := url.ParseQuery(rest)
	if err != nil {
		return "", 0, 0, "", nil, errors.New("invalid plaud list cursor encoding")
	}
	if s := vals.Get("since"); s != "" {
		if sinceMs, err = strconv.ParseInt(s, 10, 64); err != nil || sinceMs < 0 {
			return "", 0, 0, "", nil, errors.New("invalid plaud list cursor since timestamp")
		}
	}
	if m := vals.Get("max"); m != "" {
		if maxSeenMs, err = strconv.ParseInt(m, 10, 64); err != nil || maxSeenMs < 0 {
			return "", 0, 0, "", nil, errors.New("invalid plaud list cursor max timestamp")
		}
	}
	return vals.Get("s"), sinceMs, maxSeenMs, vals.Get("cursor"), vals["id"], nil
}
