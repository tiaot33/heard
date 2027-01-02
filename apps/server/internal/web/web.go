package web

import (
	"bytes"
	"cmp"
	"crypto/subtle"
	"embed"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/service"
)

// Build frontend assets first with `make web-build` (or `cd apps/server/web && npm run build`).
// Keeping `dist/` untracked prevents clean checkouts from silently building a binary without the Web UI.
//go:embed dist/*
var distEmbedFS embed.FS

const (
	uiContentSecurityPolicy = "default-src 'self'; media-src 'self' blob:; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'"
	maxActionBodyBytes      = 64 << 10
	responseWriteDeadline   = 30 * time.Second
)

var errInvalidStoragePath = errors.New("invalid audio storage path")

type Config struct {
	Service       *service.Service
	ArchiveDir    string
	AuthToken     string
	Logger        *slog.Logger
	AudioSessions *AudioSessionStore
}

type Handler struct {
	appSvc        *service.Service
	archiveDir    string
	authToken     []byte
	logger        *slog.Logger
	audioSessions *AudioSessionStore
	sliceCache    *audioSliceCache
	staticRoot    fs.FS
	mux           *http.ServeMux
}

func New(cfg Config) (*Handler, error) {
	if cfg.Service == nil {
		return nil, errors.New("service is required")
	}
	if strings.TrimSpace(cfg.ArchiveDir) == "" {
		return nil, errors.New("archive directory is required")
	}
	absArchive, err := filepath.Abs(cfg.ArchiveDir)
	if err != nil {
		return nil, err
	}
	staticRoot, err := fs.Sub(distEmbedFS, "dist")
	if err != nil {
		return nil, err
	}
	if err := validateStaticRoot(staticRoot); err != nil {
		return nil, err
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	audioSessions := cfg.AudioSessions
	if audioSessions == nil {
		audioSessions = NewAudioSessionStore(defaultAudioSessionMaxEntries, defaultAudioSessionTTL)
	}

	h := &Handler{
		appSvc:        cfg.Service,
		archiveDir:    absArchive,
		authToken:     []byte(cfg.AuthToken),
		logger:        logger,
		audioSessions: audioSessions,
		sliceCache:    newAudioSliceCache(""),
		staticRoot:    staticRoot,
		mux:           http.NewServeMux(),
	}
	h.RegisterRoutes(h.mux)
	return h, nil
}

func (h *Handler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", h.handleIndex)
	mux.HandleFunc("GET /favicon.svg", h.handleFavicon)
	mux.HandleFunc("GET /assets/{file...}", h.handleAsset)

	mux.HandleFunc("POST /api/v1/web/audio-session", h.requireBearer(h.handleCreateAudioSession))
	mux.HandleFunc("DELETE /api/v1/web/audio-session", h.handleDeleteAudioSession)

	mux.HandleFunc("GET /api/v1/stats", h.requireBearer(h.handleGetStats))
	mux.HandleFunc("GET /api/v1/sessions", h.requireBearer(h.handleListSessions))
	mux.HandleFunc("GET /api/v1/sessions/{session_id}", h.requireBearer(h.handleGetSessionDetail))
	mux.HandleFunc("GET /api/v1/sessions/{session_id}/transcript", h.requireBearer(h.handleGetTranscript))

	// Method "GET" matches both GET and HEAD in Go's http.ServeMux.
	mux.HandleFunc("GET /api/v1/sessions/{session_id}/audio", h.requireAudioAuth(h.handleStreamAudio))
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) ArchiveDir() string {
	return h.archiveDir
}

func validateStaticRoot(root fs.FS) error {
	if _, err := fs.Stat(root, "index.html"); err != nil {
		return errors.New("embedded web UI assets missing (dist/index.html not found): run 'make web-build' or 'cd apps/server/web && npm run build' before building")
	}
	return nil
}

func (h *Handler) hasValidBearer(r *http.Request) bool {
	if len(bytes.TrimSpace(h.authToken)) == 0 {
		return false
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), h.authToken) == 1
}

func (h *Handler) hasValidAudioCookie(r *http.Request) bool {
	c, err := r.Cookie(AudioSessionCookieName)
	if err != nil || c.Value == "" {
		return false
	}
	return h.audioSessions.Validate(c.Value)
}

func (h *Handler) requireBearer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.hasValidBearer(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (h *Handler) requireAudioAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.hasValidBearer(r) && !h.hasValidAudioCookie(r) {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func setUISecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", uiContentSecurityPolicy)
}

func (h *Handler) handleIndex(w http.ResponseWriter, r *http.Request) {
	h.serveEmbeddedFile(w, r, "index.html", "text/html; charset=utf-8", "no-cache")
}

func (h *Handler) handleFavicon(w http.ResponseWriter, r *http.Request) {
	h.serveEmbeddedFile(w, r, "favicon.svg", "image/svg+xml", "no-cache")
}

func (h *Handler) handleAsset(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.PathValue("file"))
	if raw == "" || strings.ContainsAny(raw, "\\\x00") {
		http.NotFound(w, r)
		return
	}
	cleaned := path.Clean("/" + raw)
	name := strings.TrimPrefix(cleaned, "/")
	if name == "" || name == "." || name == "index.html" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	if name == "favicon.svg" {
		h.serveEmbeddedFile(w, r, "favicon.svg", "image/svg+xml", "no-cache")
		return
	}
	ct := assetContentType(name)
	h.serveEmbeddedFile(w, r, path.Join("assets", name), ct, "public, max-age=31536000, immutable")
}

func (h *Handler) serveEmbeddedFile(w http.ResponseWriter, r *http.Request, name, contentType, cacheControl string) {
	data, err := fs.ReadFile(h.staticRoot, name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(responseWriteDeadline))
	setUISecurityHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func assetContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".html":
		return "text/html; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	default:
		if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
			return ct
		}
		return "application/octet-stream"
	}
}

func parseStrictQuery(w http.ResponseWriter, r *http.Request) (url.Values, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return nil, false
	}
	return q, true
}

func (h *Handler) handleCreateAudioSession(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	if c, err := r.Cookie(AudioSessionCookieName); err == nil && c.Value != "" {
		h.audioSessions.RevokeToken(c.Value)
	}
	token, sessionID, ttl, err := h.audioSessions.Mint()
	if err != nil {
		h.logger.Error("mint audio session failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	setAudioSessionCookie(w, r, token, ttl)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                 true,
		"session_id":         sessionID,
		"expires_in_seconds": int(ttl.Seconds()),
	})
}

func (h *Handler) handleDeleteAudioSession(w http.ResponseWriter, r *http.Request) {
	q, ok := parseStrictQuery(w, r)
	if !ok {
		return
	}
	if c, err := r.Cookie(AudioSessionCookieName); err == nil && c.Value != "" {
		h.audioSessions.RevokeToken(c.Value)
	} else if h.hasValidBearer(r) {
		if sid := strings.TrimSpace(q.Get("session_id")); sid != "" {
			h.audioSessions.RevokeByID(sid)
		} else if strings.EqualFold(strings.TrimSpace(q.Get("all")), "true") {
			h.audioSessions.RevokeAll()
		}
	}
	clearAudioSessionCookie(w, r)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *Handler) handleGetStats(w http.ResponseWriter, r *http.Request) {
	q, ok := parseStrictQuery(w, r)
	if !ok {
		return
	}
	var includeNoise bool
	if rawNoise := strings.TrimSpace(q.Get("include_noise")); rawNoise != "" {
		parsed, err := strconv.ParseBool(rawNoise)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_noise must be a boolean")
			return
		}
		includeNoise = parsed
	}
	var includeDuplicates bool
	if rawDup := strings.TrimSpace(q.Get("include_duplicates")); rawDup != "" {
		parsed, err := strconv.ParseBool(rawDup)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_duplicates must be a boolean")
			return
		}
		includeDuplicates = parsed
	}
	granularity := cmp.Or(strings.TrimSpace(q.Get("granularity")), strings.TrimSpace(q.Get("period")), "week")
	out, err := h.appSvc.GetVoiceStats(r.Context(), service.GetVoiceStatsInput{
		Period:            granularity,
		Timezone:          q.Get("timezone"),
		From:              q.Get("from"),
		To:                q.Get("to"),
		IncludeNoise:      includeNoise,
		IncludeDuplicates: includeDuplicates,
	})
	if err != nil {
		h.writeServiceError(w, "get voice stats", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q, ok := parseStrictQuery(w, r)
	if !ok {
		return
	}
	var limit int
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = n
	}
	var includeNoise bool
	if rawNoise := strings.TrimSpace(q.Get("include_noise")); rawNoise != "" {
		parsed, err := strconv.ParseBool(rawNoise)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_noise must be a boolean")
			return
		}
		includeNoise = parsed
	}
	var includeDuplicates bool
	if rawDup := strings.TrimSpace(q.Get("include_duplicates")); rawDup != "" {
		parsed, err := strconv.ParseBool(rawDup)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_duplicates must be a boolean")
			return
		}
		includeDuplicates = parsed
	}
	var includeNotParticipated bool
	if rawNP := strings.TrimSpace(q.Get("include_not_participated")); rawNP != "" {
		parsed, err := strconv.ParseBool(rawNP)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_not_participated must be a boolean")
			return
		}
		includeNotParticipated = parsed
	}
	var selfParticipated *bool
	if rawSP := strings.TrimSpace(q.Get("self_participated")); rawSP != "" {
		if strings.EqualFold(rawSP, "all") {
			includeNotParticipated = true
		} else {
			parsed, err := strconv.ParseBool(rawSP)
			if err != nil {
				writeError(w, http.StatusBadRequest, "self_participated must be a boolean or 'all'")
				return
			}
			selfParticipated = new(parsed)
		}
	}
	out, err := h.appSvc.ListSessions(r.Context(), service.ListSessionsInput{
		Date:                   q.Get("date"),
		Timezone:               q.Get("timezone"),
		Order:                  q.Get("order"),
		From:                   q.Get("from"),
		To:                     q.Get("to"),
		SourceType:             q.Get("source_type"),
		SourceApp:              q.Get("source_app"),
		Speaker:                q.Get("speaker"),
		Kind:                   q.Get("kind"),
		IncludeNoise:           includeNoise,
		IncludeDuplicates:      includeDuplicates,
		IncludeNotParticipated: includeNotParticipated,
		SelfParticipated:       selfParticipated,
		Tag:                    q.Get("tag"),
		Limit:                  limit,
		Cursor:                 q.Get("cursor"),
	})
	if err != nil {
		h.writeServiceError(w, "list sessions", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type SessionDetailResponse struct {
	service.SessionOverview
	HasCorrectedSegments bool                        `json:"has_corrected_segments,omitzero"`
	AudioAssets          []service.SessionAudioAsset `json:"audio_assets"`
	Job                  *service.SessionJobStatus   `json:"job,omitempty"`
}

func (h *Handler) handleGetSessionDetail(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	overview, err := h.appSvc.GetSessionOverview(r.Context(), sessionID)
	if err != nil {
		h.writeServiceError(w, "get session overview", err)
		return
	}
	hasCorrected, err := h.appSvc.HasCorrectedTranscriptSegments(r.Context(), sessionID)
	if err != nil {
		h.writeServiceError(w, "check corrected transcript segments", err)
		return
	}
	assets, err := h.appSvc.ListSessionAudioAssets(r.Context(), sessionID)
	if err != nil {
		h.writeServiceError(w, "list session audio assets", err)
		return
	}
	jobStatus, err := h.appSvc.GetSessionLatestJob(r.Context(), sessionID)
	if err != nil {
		h.writeServiceError(w, "get session latest job", err)
		return
	}
	writeJSON(w, http.StatusOK, SessionDetailResponse{
		SessionOverview:      overview,
		HasCorrectedSegments: hasCorrected,
		AudioAssets:          assets,
		Job:                  jobStatus,
	})
}

func (h *Handler) handleGetTranscript(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	q, ok := parseStrictQuery(w, r)
	if !ok {
		return
	}

	var (
		page              *int
		fromMs            *int64
		fromSeq           *int
		pageSize          int
		includeRawSources bool
	)
	if raw := strings.TrimSpace(q.Get("page")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "page must be an integer")
			return
		}
		page = new(v)
	}
	if raw := strings.TrimSpace(q.Get("from_ms")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from_ms must be an integer")
			return
		}
		fromMs = new(v)
	}
	if raw := strings.TrimSpace(q.Get("from_seq")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "from_seq must be an integer")
			return
		}
		fromSeq = new(v)
	}
	if raw := strings.TrimSpace(q.Get("page_size")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 {
			writeError(w, http.StatusBadRequest, "page_size must be a positive integer")
			return
		}
		pageSize = v
	}
	if raw := strings.TrimSpace(q.Get("include_raw_sources")); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "include_raw_sources must be a boolean")
			return
		}
		includeRawSources = parsed
	}

	out, err := h.appSvc.GetTranscriptPage(r.Context(), service.GetTranscriptPageInput{
		SessionID:         sessionID,
		Page:              page,
		FromMs:            fromMs,
		FromSeq:           fromSeq,
		PageSize:          pageSize,
		IncludeRawSources: includeRawSources,
	})
	if err != nil {
		h.writeServiceError(w, "get transcript page", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleStreamAudio(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	q, ok := parseStrictQuery(w, r)
	if !ok {
		return
	}
	assetID := strings.TrimSpace(q.Get("asset_id"))
	var wantSlice bool
	if rawSlice := strings.TrimSpace(q.Get("slice")); rawSlice != "" {
		parsed, err := strconv.ParseBool(rawSlice)
		if err != nil {
			writeError(w, http.StatusBadRequest, "slice must be a boolean")
			return
		}
		wantSlice = parsed
	}

	asset, err := h.appSvc.ResolveSessionAudioAsset(r.Context(), sessionID, assetID)
	if err != nil {
		h.writeServiceError(w, "resolve session audio asset", err)
		return
	}

	f, info, subRel, err := openConfinedArchiveFile(h.archiveDir, asset.StoragePath)
	if err != nil {
		if errors.Is(err, errInvalidStoragePath) {
			writeError(w, http.StatusForbidden, "invalid audio storage path")
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "audio file not found")
			return
		}
		h.logger.Error("open audio asset failed", "session_id", sessionID, "asset_id", asset.ID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	defer f.Close()

	filename := sanitizeAudioFilename(asset.OriginalFilename, subRel)

	if wantSlice && asset.SourceEndMs > asset.SourceOffsetMs {
		srcPath := filepath.Join(h.archiveDir, filepath.FromSlash(subRel))
		cache := h.sliceCache
		if cache == nil {
			cache = newAudioSliceCache("")
		}
		sliced, err := cache.getOrBuild(
			r.Context(),
			h.appSvc.FFmpegBin(),
			srcPath,
			info,
			asset.Codec,
			filename,
			max(int64(0), asset.SourceOffsetMs),
			asset.SourceEndMs,
		)
		if err != nil {
			h.logger.Warn("slice audio asset for playback failed", "session_id", sessionID, "asset_id", asset.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to slice audio episode")
			return
		}
		sf, err := os.Open(sliced.path)
		if err != nil {
			h.logger.Warn("open sliced audio cache file failed", "session_id", sessionID, "asset_id", asset.ID, "err", err)
			writeError(w, http.StatusInternalServerError, "failed to read sliced audio episode")
			return
		}
		defer sf.Close()
		sInfo, err := sf.Stat()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to stat sliced audio episode")
			return
		}
		sliceName := filename
		if sliced.ext != "" && !strings.EqualFold(filepath.Ext(sliceName), sliced.ext) {
			sliceName = strings.TrimSuffix(sliceName, filepath.Ext(sliceName)) + sliced.ext
		}
		w.Header().Set("Content-Type", sliced.contentType)
		if disp := mime.FormatMediaType("inline", map[string]string{"filename": sliceName}); disp != "" {
			w.Header().Set("Content-Disposition", disp)
		}
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Heard-Audio-Sliced", "1")
		rw := newRollingDeadlineResponseWriter(w, responseWriteDeadline)
		http.ServeContent(rw, r, sliceName, sInfo.ModTime(), sf)
		return
	}

	w.Header().Set("Content-Type", audioContentType(asset.Codec, filename))
	if disp := mime.FormatMediaType("inline", map[string]string{"filename": filename}); disp != "" {
		w.Header().Set("Content-Disposition", disp)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	rw := newRollingDeadlineResponseWriter(w, responseWriteDeadline)
	http.ServeContent(rw, r, filename, info.ModTime(), f)
}

type rollingDeadlineResponseWriter struct {
	w        http.ResponseWriter
	rc       *http.ResponseController
	deadline time.Duration
}

func newRollingDeadlineResponseWriter(w http.ResponseWriter, d time.Duration) *rollingDeadlineResponseWriter {
	return &rollingDeadlineResponseWriter{
		w:        w,
		rc:       http.NewResponseController(w),
		deadline: d,
	}
}

func (rw *rollingDeadlineResponseWriter) Header() http.Header {
	return rw.w.Header()
}

func (rw *rollingDeadlineResponseWriter) WriteHeader(statusCode int) {
	_ = rw.rc.SetWriteDeadline(time.Now().Add(rw.deadline))
	rw.w.WriteHeader(statusCode)
}

func (rw *rollingDeadlineResponseWriter) Write(p []byte) (int, error) {
	_ = rw.rc.SetWriteDeadline(time.Now().Add(rw.deadline))
	return rw.w.Write(p)
}

func (rw *rollingDeadlineResponseWriter) Unwrap() http.ResponseWriter {
	return rw.w
}

func sanitizeAudioFilename(originalFilename, subRel string) string {
	clean := func(raw string) string {
		normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/")
		normalized = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, normalized)
		base := strings.TrimSpace(path.Base(normalized))
		if base == "" || base == "." || base == "/" {
			return ""
		}
		return base
	}
	return cmp.Or(clean(originalFilename), clean(subRel), "audio")
}

func openConfinedArchiveFile(archiveDir, storagePath string) (*os.File, os.FileInfo, string, error) {
	subRel, err := validateArchiveSubPath(storagePath)
	if err != nil {
		return nil, nil, "", err
	}

	root, err := os.OpenRoot(archiveDir)
	if err != nil {
		return nil, nil, "", err
	}
	defer root.Close()

	var (
		prefix   string
		leafInfo os.FileInfo
	)
	for seg := range strings.SplitSeq(subRel, "/") {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		linfo, err := root.Lstat(prefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, "", os.ErrNotExist
			}
			return nil, nil, "", errInvalidStoragePath
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil, nil, "", errInvalidStoragePath
		}
		leafInfo = linfo
	}

	if leafInfo == nil || !leafInfo.Mode().IsRegular() {
		return nil, nil, "", errInvalidStoragePath
	}

	f, err := root.Open(subRel)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, "", os.ErrNotExist
		}
		return nil, nil, "", errInvalidStoragePath
	}

	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, "", err
	}
	if !info.Mode().IsRegular() || !os.SameFile(leafInfo, info) {
		_ = f.Close()
		return nil, nil, "", errInvalidStoragePath
	}
	if info.Size() <= 0 {
		_ = f.Close()
		return nil, nil, "", os.ErrNotExist
	}
	return f, info, subRel, nil
}

func validateArchiveSubPath(storagePath string) (string, error) {
	if storagePath == "" || strings.ContainsAny(storagePath, "\\\x00") {
		return "", errInvalidStoragePath
	}
	if strings.HasPrefix(storagePath, "/") || filepath.IsAbs(storagePath) {
		return "", errInvalidStoragePath
	}
	subRel, ok := strings.CutPrefix(storagePath, "archive/")
	if !ok || subRel == "" {
		return "", errInvalidStoragePath
	}
	for seg := range strings.SplitSeq(subRel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errInvalidStoragePath
		}
	}
	if path.Clean(subRel) != subRel {
		return "", errInvalidStoragePath
	}
	return subRel, nil
}

func audioContentType(codec, filename string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "wav":
		return "audio/wav"
	case "m4a":
		return "audio/mp4"
	case "mp3":
		return "audio/mpeg"
	case "ogg_opus", "ogg", "opus":
		return "audio/ogg"
	case "webm":
		return "audio/webm"
	case "flac":
		return "audio/flac"
	}
	switch strings.ToLower(path.Ext(strings.TrimSpace(filename))) {
	case ".wav":
		return "audio/wav"
	case ".m4a", ".mp4":
		return "audio/mp4"
	case ".mp3":
		return "audio/mpeg"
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

func validateEmptyActionBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil {
		return true
	}
	if r.ContentLength > maxActionBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxActionBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return false
		}
		writeError(w, http.StatusBadRequest, "failed reading request body")
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	if trimmed[0] != '{' {
		writeError(w, http.StatusBadRequest, "request body must be empty or an empty JSON object")
		return false
	}
	var empty struct{}
	if err := json.Unmarshal(trimmed, &empty, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "request body must be empty or an empty JSON object")
		return false
	}
	return true
}

func (h *Handler) writeServiceError(w http.ResponseWriter, op string, err error) {
	if valErr, ok := errors.AsType[*service.ValidationError](err); ok {
		writeError(w, http.StatusBadRequest, valErr.Error())
		return
	}
	if errors.Is(err, service.ErrNotFound) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, service.ErrConflict) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, service.ErrGone) {
		writeError(w, http.StatusGone, err.Error())
		return
	}
	h.logger.Error(op+" failed", "err", err)
	writeError(w, http.StatusInternalServerError, "internal server error")
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"encode response failed"}`, http.StatusInternalServerError)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(responseWriteDeadline))
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
