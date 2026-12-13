package httpapi

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/mcp"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

const (
	maxMetaPartBytes        = 1 << 20
	maxDraftActionBodyBytes = 64 << 10
	maxHotwordsBodyBytes    = 128 << 10
	maxPlaudTokenBodyBytes  = pullsync.MaxPlaudTokenImportBytes
	responseWriteDeadline   = 30 * time.Second
)

type HandlerOption func(*Handler)

func WithService(appSvc *service.Service) HandlerOption {
	return func(h *Handler) {
		h.appSvc = appSvc
	}
}

func WithWebUI(archiveDir string) HandlerOption {
	return func(h *Handler) {
		h.webArchiveDir = strings.TrimSpace(archiveDir)
	}
}

func WithWebHandler(webHandler *web.Handler) HandlerOption {
	return func(h *Handler) {
		h.webHandler = webHandler
	}
}

func WithPullSync(mgr *pullsync.Manager) HandlerOption {
	return func(h *Handler) {
		h.pullSync = mgr
	}
}

type Handler struct {
	svc            *ingest.Service
	appSvc         *service.Service
	pullSync       *pullsync.Manager
	webArchiveDir  string
	webHandler     *web.Handler
	authToken      []byte
	maxUploadBytes int64
	logger         *slog.Logger
	mux            *http.ServeMux
	inFlight       sync.WaitGroup
}

func NewHandler(svc *ingest.Service, authToken string, maxUploadBytes int64, logger *slog.Logger, opts ...HandlerOption) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		svc:            svc,
		authToken:      []byte(authToken),
		maxUploadBytes: maxUploadBytes,
		logger:         logger,
		mux:            http.NewServeMux(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.mux.HandleFunc("POST /api/v1/ingest/upload", h.requireAuth(h.handleUpload))
	h.mux.HandleFunc("GET /api/v1/jobs/{job_id}", h.requireAuth(h.handleGetJob))
	if h.appSvc != nil {
		mcpHandler := mcp.NewStreamableHTTPHandler(h.appSvc, logger)
		h.mux.Handle("/mcp", h.requireAuth(mcpHandler.ServeHTTP))
		h.mux.HandleFunc("GET /api/v1/drafts", h.requireAuth(h.handleListDrafts))
		h.mux.HandleFunc("POST /api/v1/drafts/{draft_id}/approve", h.requireAuth(h.handleApproveDraft))
		h.mux.HandleFunc("POST /api/v1/drafts/{draft_id}/reject", h.requireAuth(h.handleRejectDraft))
		h.mux.HandleFunc("GET /api/v1/hotwords", h.requireAuth(h.handleListHotwords))
		h.mux.HandleFunc("POST /api/v1/hotwords", h.requireAuth(h.handleAddHotwords))
		h.mux.HandleFunc("DELETE /api/v1/hotwords", h.requireAuth(h.handleDeleteHotwords))
	}
	if h.pullSync != nil {
		h.mux.HandleFunc("GET /api/v1/pullsync/status", h.requireAuth(h.handlePullSyncStatus))
		h.mux.HandleFunc("POST /api/v1/pullsync/{source}/sync", h.requireAuth(h.handlePullSyncTrigger))
		h.mux.HandleFunc("POST /api/v1/pullsync/plaud/token", h.requireAuth(h.handlePlaudTokenImport))
	}
	if h.webHandler != nil {
		h.webHandler.RegisterRoutes(h.mux)
	} else if h.webArchiveDir != "" {
		if h.appSvc == nil {
			logger.Warn("WithWebUI configured without WithService; web UI routes disabled")
		} else {
			webHandler, err := web.New(web.Config{
				Service:    h.appSvc,
				ArchiveDir: h.webArchiveDir,
				AuthToken:  authToken,
				Logger:     logger,
			})
			if err != nil {
				logger.Error("init web UI handler failed", "err", err)
			} else {
				webHandler.RegisterRoutes(h.mux)
			}
		}
	}
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.inFlight.Add(1)
	defer h.inFlight.Done()
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) Wait(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		h.inFlight.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}

func (h *Handler) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(bytes.TrimSpace(h.authToken)) == 0 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), h.authToken) != 1 {
			writeError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next(w, r)
	}
}

func (h *Handler) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (h *Handler) handleUpload(w http.ResponseWriter, r *http.Request) {
	if h.maxUploadBytes > 0 {
		if r.ContentLength > h.maxUploadBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, h.maxUploadBytes)
	}

	mediaType, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/form-data" || params["boundary"] == "" {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data request")
		return
	}
	boundaryObs := newClosingBoundaryObserver(r.Body, params["boundary"])
	mr := multipart.NewReader(boundaryObs, params["boundary"])

	var (
		meta    ingest.Meta
		hasMeta bool
		staged  *ingest.StagedFile
	)
	defer func() {
		if staged != nil {
			staged.Cleanup()
		}
	}()

	for {
		part, err := mr.NextPart()
		// mime/multipart wraps io.EOF on truncated headers and returns raw io.EOF after non-final boundaries, so require closing "--boundary--".
		if err == io.EOF {
			if !boundaryObs.SawClosingBoundary() {
				writeError(w, http.StatusBadRequest, "truncated multipart stream: missing closing boundary")
				return
			}
			break
		}
		if err != nil {
			if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
				writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
				return
			}
			writeError(w, http.StatusBadRequest, "failed reading multipart stream")
			return
		}

		switch part.FormName() {
		case "meta":
			if hasMeta {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "duplicate meta part")
				return
			}
			raw, readErr := io.ReadAll(io.LimitReader(part, maxMetaPartBytes+1))
			_ = part.Close()
			if readErr != nil {
				if _, isMax := errors.AsType[*http.MaxBytesError](readErr); isMax {
					writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
					return
				}
				writeError(w, http.StatusBadRequest, "failed reading meta part")
				return
			}
			if int64(len(raw)) > maxMetaPartBytes {
				writeError(w, http.StatusBadRequest, "meta part exceeds 1 MiB limit")
				return
			}
			parsed, valErr := ingest.ParseAndValidateMeta(raw)
			if valErr != nil {
				writeError(w, http.StatusBadRequest, valErr.Error())
				return
			}
			meta = parsed
			hasMeta = true

		case "audio":
			if staged != nil {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "duplicate audio part")
				return
			}
			sf, stageErr := h.svc.StageStream(part, part.FileName())
			_ = part.Close()
			if stageErr != nil {
				if _, isMax := errors.AsType[*http.MaxBytesError](stageErr); isMax {
					writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
					return
				}
				if _, isRead := errors.AsType[*ingest.StreamReadError](stageErr); isRead {
					writeError(w, http.StatusBadRequest, "failed reading uploaded audio stream")
					return
				}
				h.logger.Error("stage audio stream failed", "err", stageErr)
				writeError(w, http.StatusInternalServerError, "failed storing uploaded audio")
				return
			}
			staged = sf

		default:
			_, copyErr := io.Copy(io.Discard, part)
			_ = part.Close()
			if copyErr != nil {
				if _, isMax := errors.AsType[*http.MaxBytesError](copyErr); isMax {
					writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
					return
				}
				writeError(w, http.StatusBadRequest, "failed reading multipart part")
				return
			}
		}
	}

	// Drain multipart epilogue so MaxBytesReader enforces maxUploadBytes over the full body.
	if _, drainErr := io.Copy(io.Discard, r.Body); drainErr != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](drainErr); isMax {
			writeError(w, http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size")
			return
		}
		writeError(w, http.StatusBadRequest, "failed reading request body")
		return
	}

	if !hasMeta {
		writeError(w, http.StatusBadRequest, "missing required meta part")
		return
	}
	if staged == nil {
		writeError(w, http.StatusBadRequest, "missing required audio part")
		return
	}

	res, err := h.svc.IngestStaged(r.Context(), meta, staged)
	if err != nil {
		if valErr, ok := errors.AsType[*ingest.ValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		h.logger.Error("ingest staged audio failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	status := http.StatusCreated
	if res.Deduplicated {
		status = http.StatusOK
	}
	writeJSON(w, status, res)
}

func (h *Handler) handleGetJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("job_id")
	if strings.TrimSpace(jobID) == "" {
		writeError(w, http.StatusBadRequest, "job_id is required")
		return
	}

	job, err := h.svc.GetJob(r.Context(), jobID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "job not found")
			return
		}
		h.logger.Error("get job failed", "job_id", jobID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}

	writeJSON(w, http.StatusOK, job)
}

func (h *Handler) handleListDrafts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	drafts, err := h.appSvc.ListDrafts(r.Context(), service.ListDraftsInput{
		SessionID: q.Get("session_id"),
		Status:    q.Get("status"),
	})
	if err != nil {
		h.writeServiceError(w, "list drafts", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"drafts": drafts})
}

func (h *Handler) handleApproveDraft(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	draftID := r.PathValue("draft_id")
	item, err := h.appSvc.ApproveDraft(r.Context(), draftID)
	if err != nil {
		h.writeServiceError(w, "approve draft", err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) handleRejectDraft(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	draftID := r.PathValue("draft_id")
	item, err := h.appSvc.RejectDraft(r.Context(), draftID)
	if err != nil {
		h.writeServiceError(w, "reject draft", err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (h *Handler) handleListHotwords(w http.ResponseWriter, r *http.Request) {
	items, err := h.appSvc.ListHotwords(r.Context())
	if err != nil {
		h.writeServiceError(w, "list hotwords", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hotwords": items})
}

func (h *Handler) handleAddHotwords(w http.ResponseWriter, r *http.Request) {
	terms, ok := decodeHotwordsTermsBody(w, r)
	if !ok {
		return
	}
	out, err := h.appSvc.AddHotwords(r.Context(), terms)
	if err != nil {
		h.writeServiceError(w, "add hotwords", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleDeleteHotwords(w http.ResponseWriter, r *http.Request) {
	terms, ok := decodeHotwordsTermsBody(w, r)
	if !ok {
		return
	}
	out, err := h.appSvc.DeleteHotwords(r.Context(), terms)
	if err != nil {
		h.writeServiceError(w, "delete hotwords", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handlePullSyncStatus(w http.ResponseWriter, r *http.Request) {
	status, err := h.pullSync.Status(r.Context())
	if err != nil {
		h.logger.Error("get pullsync status failed", "err", h.pullSync.SanitizeError(err))
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (h *Handler) handlePullSyncTrigger(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	source := strings.TrimSpace(r.PathValue("source"))
	stats, err := h.pullSync.SyncSource(r.Context(), source)
	if err != nil {
		switch {
		case errors.Is(err, pullsync.ErrUnknownSource):
			writeError(w, http.StatusNotFound, "unknown pullsync source")
		case errors.Is(err, pullsync.ErrSourceDisabled):
			writeError(w, http.StatusConflict, err.Error())
		case errors.Is(err, db.ErrPullSyncCursorConflict):
			writeError(w, http.StatusConflict, "pullsync cursor conflict; retry")
		case errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled):
			writeError(w, http.StatusGatewayTimeout, "pullsync timed out or canceled")
		default:
			sanitized := h.pullSync.SanitizeError(err)
			h.logger.Warn("manual pullsync failed", "source", source, "err", sanitized)
			writeError(w, http.StatusBadGateway, sanitized)
		}
		return
	}
	writeJSON(w, http.StatusOK, stats)
}

func (h *Handler) handlePlaudTokenImport(w http.ResponseWriter, r *http.Request) {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "plaud token payload must not be empty")
		return
	}
	if r.ContentLength > maxPlaudTokenBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPlaudTokenBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return
		}
		writeError(w, http.StatusBadRequest, "failed reading request body")
		return
	}

	status, err := h.pullSync.ImportPlaudToken(r.Context(), raw)
	if err != nil {
		if valErr, ok := errors.AsType[*pullsync.PlaudTokenValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			writeError(w, http.StatusGatewayTimeout, "plaud token import timed out or canceled")
			return
		}
		sanitized := h.pullSync.SanitizeError(err)
		h.logger.Error("import plaud token failed", "err", sanitized)
		writeError(w, http.StatusInternalServerError, sanitized)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func decodeHotwordsTermsBody(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object with a terms array")
		return nil, false
	}
	if r.ContentLength > maxHotwordsBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxHotwordsBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return nil, false
		}
		writeError(w, http.StatusBadRequest, "failed reading request body")
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object with a terms array")
		return nil, false
	}
	var payload struct {
		Terms []string `json:"terms"`
	}
	if err := json.Unmarshal(trimmed, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid hotwords request body")
		return nil, false
	}
	return payload.Terms, true
}

func validateEmptyActionBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil {
		return true
	}
	if r.ContentLength > maxDraftActionBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDraftActionBodyBytes)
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
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// Tracks RFC 2046 "--<boundary>--" because stdlib mime/multipart returns raw io.EOF if EOF follows a non-final boundary.
type closingBoundaryObserver struct {
	r       io.Reader
	closing []byte
	line    []byte
	lineCap int
	tooLong bool
	seen    bool
}

func newClosingBoundaryObserver(r io.Reader, boundary string) *closingBoundaryObserver {
	closing := []byte("--" + boundary + "--")
	return &closingBoundaryObserver{
		r:       r,
		closing: closing,
		lineCap: len(closing) + 64,
	}
}

func (o *closingBoundaryObserver) Read(p []byte) (int, error) {
	n, err := o.r.Read(p)
	if n > 0 && !o.seen {
		o.feed(p[:n])
	}
	if err == io.EOF && !o.seen {
		o.checkCurrentLine()
	}
	return n, err
}

func (o *closingBoundaryObserver) SawClosingBoundary() bool {
	if !o.seen {
		o.checkCurrentLine()
	}
	return o.seen
}

func (o *closingBoundaryObserver) feed(chunk []byte) {
	for len(chunk) > 0 && !o.seen {
		if idx := bytes.IndexByte(chunk, '\n'); idx >= 0 {
			o.appendToLine(chunk[:idx])
			o.checkCurrentLine()
			o.line = o.line[:0]
			o.tooLong = false
			chunk = chunk[idx+1:]
		} else {
			o.appendToLine(chunk)
			return
		}
	}
}

func (o *closingBoundaryObserver) appendToLine(b []byte) {
	if o.tooLong {
		return
	}
	if len(o.line)+len(b) > o.lineCap {
		o.tooLong = true
		return
	}
	o.line = append(o.line, b...)
}

func (o *closingBoundaryObserver) checkCurrentLine() {
	if o.tooLong || len(o.line) < len(o.closing) {
		return
	}
	line := bytes.TrimSuffix(o.line, []byte{'\r'})
	rest, ok := bytes.CutPrefix(line, o.closing)
	if !ok {
		return
	}
	for _, c := range rest {
		if c != ' ' && c != '\t' {
			return
		}
	}
	o.seen = true
}
