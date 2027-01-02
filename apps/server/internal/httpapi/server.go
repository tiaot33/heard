package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/mcp"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

const (
	maxMetaPartBytes          = 1 << 20
	maxDraftActionBodyBytes   = 64 << 10
	maxHotwordsBodyBytes      = 128 << 10
	maxSessionUpdateBodyBytes = 256 << 10
	maxPlaudTokenBodyBytes    = pullsync.MaxPlaudTokenImportBytes
	defaultSearchAPILimit     = 20
	maxSearchAPILimit         = 100
	responseWriteDeadline     = 30 * time.Second
	defaultUploadReadIdleTime = 60 * time.Second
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

type LocalInferRuntimeStatus struct {
	Backend          string `json:"backend,omitempty"`
	Threads          int    `json:"threads"`
	Preload          bool   `json:"preload"`
	IdleUnloadSec    uint64 `json:"idle_unload_sec"`
	MaxUploadBytes   uint64 `json:"max_upload_bytes"`
	UploadTimeoutSec uint64 `json:"upload_timeout_sec"`
	AutoDownload     bool   `json:"auto_download"`
}

type LocalInferNodeStatus struct {
	Configured      bool                     `json:"configured"`
	Discovered      bool                     `json:"discovered"`
	Active          bool                     `json:"active"`
	Online          bool                     `json:"online"`
	URL             string                   `json:"url,omitempty"`
	Device          string                   `json:"device,omitempty"`
	ASRBackend      string                   `json:"asr_backend,omitempty"`
	DiarizerBackend string                   `json:"diarizer_backend,omitempty"`
	AlignerBackend  string                   `json:"aligner_backend,omitempty"`
	ModelsLoaded    bool                     `json:"models_loaded"`
	ActiveJobs      int                      `json:"active_jobs"`
	QueuedJobs      int                      `json:"queued_jobs"`
	MaxQueueSize    int                      `json:"max_queue_size"`
	QueueDepth      int                      `json:"queue_depth"`
	Paused          bool                     `json:"paused"`
	PausedAt        string                   `json:"paused_at,omitempty"`
	PauseReason     string                   `json:"pause_reason,omitempty"`
	Runtime         *LocalInferRuntimeStatus `json:"runtime,omitempty"`
	LastCheckedAt   string                   `json:"last_checked_at,omitempty"`
	LastError       string                   `json:"last_error,omitempty"`
}

type Capabilities struct {
	Version                 string                `json:"version"`
	MaxUploadBytes          int64                 `json:"max_upload_bytes"`
	Timezone                string                `json:"timezone"`
	ASRConfigured           bool                  `json:"asr_configured"`
	ASRBackend              string                `json:"asr_backend"`
	LocalInferActive        bool                  `json:"local_infer_active"`
	LocalInferOnline        bool                  `json:"local_infer_online"`
	LocalInfer              *LocalInferNodeStatus `json:"local_infer,omitempty"`
	LLMConfigured           bool                  `json:"llm_configured"`
	CorrectionEnabled       bool                  `json:"correction_enabled"`
	CorrectionAudioGrounded bool                  `json:"correction_audio_grounded,omitzero"`
	CorrectionAudioMode     string                `json:"correction_audio_mode,omitempty"`
	EmbeddingConfigured     bool                       `json:"embedding_configured"`
	VoiceprintEnabled       bool                       `json:"voiceprint_enabled"`
	Budget                  *service.UsageBudgetStatus `json:"budget,omitempty"`
}

type OpsStatus struct {
	ASRConfigured     bool                       `json:"asr_configured"`
	ASRBackend        string                     `json:"asr_backend"`
	VoiceprintEnabled bool                       `json:"voiceprint_enabled"`
	LocalInfer        *LocalInferNodeStatus      `json:"local_infer,omitempty"`
	Budget            *service.UsageBudgetStatus `json:"budget,omitempty"`
}

func WithCapabilities(fn func() Capabilities) HandlerOption {
	return func(h *Handler) {
		h.capabilitiesFn = fn
	}
}

func WithLocalInferProbe(fn func(context.Context)) HandlerOption {
	return func(h *Handler) {
		h.localInferProbeFn = fn
	}
}

func WithJobsWake(fn func()) HandlerOption {
	return func(h *Handler) {
		h.jobsWakeFn = fn
	}
}

func WithJobsCancel(fn func(leases ...db.CancelledJobLease)) HandlerOption {
	return func(h *Handler) {
		h.jobsCancelFn = fn
	}
}

func WithPullSync(mgr *pullsync.Manager) HandlerOption {
	return func(h *Handler) {
		h.pullSync = mgr
	}
}

func WithPipelineSettings(mgr *PipelineSettingsManager) HandlerOption {
	return func(h *Handler) {
		h.pipelineSettings = mgr
	}
}

func WithLocalInferOps(mgr *LocalInferOpsManager) HandlerOption {
	return func(h *Handler) {
		h.localInferOps = mgr
	}
}

func WithInboxDir(inboxDir string) HandlerOption {
	return func(h *Handler) {
		h.inboxDir = strings.TrimSpace(inboxDir)
	}
}

func WithUploadReadIdleTimeout(d time.Duration) HandlerOption {
	return func(h *Handler) {
		if d > 0 {
			h.uploadReadIdleTimeout = d
		}
	}
}

type Handler struct {
	svc                   *ingest.Service
	appSvc                *service.Service
	pullSync              *pullsync.Manager
	pipelineSettings      *PipelineSettingsManager
	localInferOps         *LocalInferOpsManager
	capabilitiesFn        func() Capabilities
	localInferProbeFn     func(context.Context)
	jobsWakeFn            func()
	jobsCancelFn          func(leases ...db.CancelledJobLease)
	webArchiveDir         string
	inboxDir              string
	webHandler            *web.Handler
	authToken             []byte
	maxUploadBytes        int64
	uploadReadIdleTimeout time.Duration
	logger                *slog.Logger
	mux                   *http.ServeMux
	inFlight              sync.WaitGroup
}

func NewHandler(svc *ingest.Service, authToken string, maxUploadBytes int64, logger *slog.Logger, opts ...HandlerOption) *Handler {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Handler{
		svc:                   svc,
		authToken:             []byte(authToken),
		maxUploadBytes:        maxUploadBytes,
		uploadReadIdleTimeout: defaultUploadReadIdleTime,
		logger:                logger,
		mux:                   http.NewServeMux(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	if h.localInferOps == nil && h.appSvc != nil && h.appSvc.Store() != nil {
		if autoOps, err := NewLocalInferOpsManager(LocalInferOpsManagerConfig{
			Store:          h.appSvc.Store(),
			WakeWorker:     h.jobsWakeFn,
			ProbeImmediate: h.localInferProbeFn,
		}); err == nil {
			_, _ = autoOps.LoadInitial(context.Background())
			h.localInferOps = autoOps
		}
	}
	if h.pipelineSettings != nil && h.localInferOps != nil {
		h.pipelineSettings.SetLocalInferOps(h.localInferOps)
	}
	h.mux.HandleFunc("GET /healthz", h.handleHealthz)
	h.mux.HandleFunc("GET /api/v1/capabilities", h.requireAuth(h.handleCapabilities))
	h.mux.HandleFunc("GET /api/v1/ops/status", h.requireAuth(h.handleOpsStatus))
	if h.localInferOps != nil {
		h.mux.HandleFunc("POST /api/v1/ops/local-infer/pause", h.requireAuth(h.handlePauseLocalInfer))
		h.mux.HandleFunc("POST /api/v1/ops/local-infer/resume", h.requireAuth(h.handleResumeLocalInfer))
		h.mux.HandleFunc("POST /api/v1/ops/local-infer/unload", h.requireAuth(h.handleUnloadLocalInfer))
	}
	h.mux.HandleFunc("POST /api/v1/ingest/upload", h.requireAuth(h.handleUpload))
	h.mux.HandleFunc("GET /api/v1/jobs/{job_id}", h.requireAuth(h.handleGetJob))
	h.mux.HandleFunc("GET /api/v1/inbox/failed", h.requireAuth(h.handleListInboxFailed))
	h.mux.HandleFunc("DELETE /api/v1/inbox/failed/{filename}", h.requireAuth(h.handleDeleteInboxFailed))
	h.mux.HandleFunc("POST /api/v1/inbox/failed/{filename}/retry", h.requireAuth(h.handleRetryInboxFailed))
	if h.appSvc != nil {
		mcpHandler := mcp.NewStreamableHTTPHandler(h.appSvc, logger)
		h.mux.Handle("/mcp", h.requireAuth(mcpHandler.ServeHTTP))
		h.mux.HandleFunc("GET /api/v1/drafts", h.requireAuth(h.handleListDrafts))
		h.mux.HandleFunc("GET /api/v1/drafts/count", h.requireAuth(h.handleCountDrafts))
		h.mux.HandleFunc("POST /api/v1/drafts/batch-review", h.requireAuth(h.handleBatchReviewDrafts))
		h.mux.HandleFunc("POST /api/v1/drafts/{draft_id}/approve", h.requireAuth(h.handleApproveDraft))
		h.mux.HandleFunc("POST /api/v1/drafts/{draft_id}/reject", h.requireAuth(h.handleRejectDraft))
		h.mux.HandleFunc("GET /api/v1/drafts/{draft_id}/audio-preview", h.requireAuth(h.handleDraftAudioPreview))
		h.mux.HandleFunc("GET /api/v1/sessions/{session_id}/audio-preview", h.requireAuth(h.handleSessionAudioPreview))
		h.mux.HandleFunc("GET /api/v1/hotwords", h.requireAuth(h.handleListHotwords))
		h.mux.HandleFunc("POST /api/v1/hotwords", h.requireAuth(h.handleAddHotwords))
		h.mux.HandleFunc("DELETE /api/v1/hotwords", h.requireAuth(h.handleDeleteHotwords))
		h.mux.HandleFunc("GET /api/v1/hotwords/suggestions", h.requireAuth(h.handleListHotwordSuggestions))
		h.mux.HandleFunc("POST /api/v1/hotwords/suggestions/accept", h.requireAuth(h.handleAcceptHotwordSuggestion))
		h.mux.HandleFunc("POST /api/v1/hotwords/suggestions/ignore", h.requireAuth(h.handleIgnoreHotwordSuggestion))
		h.mux.HandleFunc("POST /api/v1/hotwords/suggestions/dismiss", h.requireAuth(h.handleDismissHotwordSuggestion))
		h.mux.HandleFunc("GET /api/v1/search", h.requireAuth(h.handleSearchMemories))
		h.mux.HandleFunc("PATCH /api/v1/sessions/{session_id}", h.requireAuth(h.handleUpdateSession))
		h.mux.HandleFunc("POST /api/v1/sessions/{session_id}/transcript/restore-raw", h.requireAuth(h.handleRestoreSessionRawTranscript))
		h.mux.HandleFunc("PATCH /api/v1/sessions/{session_id}/transcript/{seq}", h.requireAuth(h.handleEditTranscriptSegment))
		h.mux.HandleFunc("POST /api/v1/sessions/{session_id}/transcript/{seq}/split", h.requireAuth(h.handleSplitTranscriptSegment))
		h.mux.HandleFunc("POST /api/v1/sessions/{session_id}/rerun", h.requireAuth(h.handleRerunSessionStage))
		h.mux.HandleFunc("POST /api/v1/sessions/{session_id}/skip", h.requireAuth(h.handleSkipSession))
		h.mux.HandleFunc("PUT /api/v1/sessions/{session_id}/speakers/{speaker_label}", h.requireAuth(h.handleRenameSessionSpeaker))
		h.mux.HandleFunc("DELETE /api/v1/sessions/{session_id}", h.requireAuth(h.handleDeleteSession))
		h.mux.HandleFunc("GET /api/v1/speakers", h.requireAuth(h.handleListSpeakers))
		h.mux.HandleFunc("PATCH /api/v1/speakers/{speaker_id}", h.requireAuth(h.handleUpdateSpeaker))
		h.mux.HandleFunc("POST /api/v1/speakers/{speaker_id}/merge", h.requireAuth(h.handleMergeSpeakers))
		h.mux.HandleFunc("GET /api/v1/speakers/{speaker_id}/embeddings", h.requireAuth(h.handleListSpeakerEmbeddings))
		h.mux.HandleFunc("DELETE /api/v1/voiceprint/embeddings/{embedding_id}", h.requireAuth(h.handleDeleteVoiceprintEmbedding))
		h.mux.HandleFunc("GET /api/v1/voiceprint/clusters", h.requireAuth(h.handleListVoiceprintClusters))
		h.mux.HandleFunc("GET /api/v1/voiceprint/status", h.requireAuth(h.handleVoiceprintStatus))
		h.mux.HandleFunc("POST /api/v1/voiceprint/backfill", h.requireAuth(h.handleVoiceprintBackfill))
		h.mux.HandleFunc("GET /api/v1/ops/embeddings/status", h.requireAuth(h.handleEmbeddingStatus))
		h.mux.HandleFunc("POST /api/v1/ops/embeddings/backfill", h.requireAuth(h.handleEmbeddingBackfill))
		h.mux.HandleFunc("GET /api/v1/jobs", h.requireAuth(h.handleListJobs))
		h.mux.HandleFunc("POST /api/v1/jobs/retry-failed", h.requireAuth(h.handleRetryAllFailedJobs))
		h.mux.HandleFunc("POST /api/v1/jobs/{job_id}/retry", h.requireAuth(h.handleRetryJob))
		h.mux.HandleFunc("POST /api/v1/jobs/{job_id}/cancel", h.requireAuth(h.handleCancelJob))
		h.mux.HandleFunc("GET /api/v1/raw-recordings", h.requireAuth(h.handleListRawRecordings))
		h.mux.HandleFunc("POST /api/v1/raw-recordings/{raw_recording_id}/reslice", h.requireAuth(h.handleResliceRawRecording))
		h.mux.HandleFunc("GET /api/v1/ops/storage", h.requireAuth(h.handleGetStorageBreakdown))
		h.mux.HandleFunc("POST /api/v1/ops/storage/prune", h.requireAuth(h.handlePruneStorage))
		h.mux.HandleFunc("GET /api/v1/ops/retention/rules", h.requireAuth(h.handleGetRetentionRules))
		h.mux.HandleFunc("PUT /api/v1/ops/retention/rules", h.requireAuth(h.handlePutRetentionRules))
		h.mux.HandleFunc("PUT /api/v1/ops/retention/rules/{rule_id}", h.requireAuth(h.handlePutRetentionRuleByID))
		h.mux.HandleFunc("DELETE /api/v1/ops/retention/rules", h.requireAuth(h.handleDeleteRetentionRule))
		h.mux.HandleFunc("DELETE /api/v1/ops/retention/rules/{rule_id}", h.requireAuth(h.handleDeleteRetentionRule))
		h.mux.HandleFunc("POST /api/v1/ops/retention/dry-run", h.requireAuth(h.handleRetentionDryRun))
		h.mux.HandleFunc("POST /api/v1/ops/retention/run", h.requireAuth(h.handleRetentionRun))
		h.mux.HandleFunc("GET /api/v1/ops/backups", h.requireAuth(h.handleListBackups))
		h.mux.HandleFunc("POST /api/v1/ops/backup", h.requireAuth(h.handleCreateBackup))
		h.mux.HandleFunc("GET /api/v1/ops/usage", h.requireAuth(h.handleGetOpsUsage))
		h.mux.HandleFunc("GET /api/v1/ops/usage/pricing", h.requireAuth(h.handleGetUsagePricing))
		h.mux.HandleFunc("PUT /api/v1/ops/usage/pricing", h.requireAuth(h.handlePutUsagePricing))
		h.mux.HandleFunc("POST /api/v1/ops/usage/pricing/sync", h.requireAuth(h.handleSyncUsagePricing))
		h.mux.HandleFunc("POST /api/v1/ops/usage/recalculate", h.requireAuth(h.handleRecalculateUsageCosts))
		h.mux.HandleFunc("GET /api/v1/ops/usage/budget", h.requireAuth(h.handleGetUsageBudget))
		h.mux.HandleFunc("PUT /api/v1/ops/usage/budget", h.requireAuth(h.handlePutUsageBudget))
		h.mux.HandleFunc("POST /api/v1/ops/usage/budget/resume", h.requireAuth(h.handleResumeUsageBudget))
		h.mux.HandleFunc("GET /api/v1/digests", h.requireAuth(h.handleGetDigest))
		h.mux.HandleFunc("POST /api/v1/digests/generate", h.requireAuth(h.handleGenerateDigest))
	}
	if h.pullSync != nil {
		h.mux.HandleFunc("GET /api/v1/pullsync/status", h.requireAuth(h.handlePullSyncStatus))
		h.mux.HandleFunc("POST /api/v1/pullsync/{source}/sync", h.requireAuth(h.handlePullSyncTrigger))
		h.mux.HandleFunc("GET /api/v1/pullsync/{source}/items", h.requireAuth(h.handlePullSyncListItems))
		h.mux.HandleFunc("DELETE /api/v1/pullsync/{source}/tombstones", h.requireAuth(h.handlePullSyncClearTombstones))
		h.mux.HandleFunc("POST /api/v1/pullsync/plaud/token", h.requireAuth(h.handlePlaudTokenImport))
	}
	if h.pipelineSettings != nil {
		h.mux.HandleFunc("GET /api/v1/settings/pipeline", h.requireAuth(h.handleGetPipelineSettings))
		h.mux.HandleFunc("PUT /api/v1/settings/pipeline", h.requireAuth(h.handlePutPipelineSettings))
		h.mux.HandleFunc("POST /api/v1/settings/pipeline/test", h.requireAuth(h.handleTestPipelineSettings))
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

func (h *Handler) currentCapabilities() Capabilities {
	var caps Capabilities
	if h.capabilitiesFn != nil {
		caps = h.capabilitiesFn()
	} else {
		caps = Capabilities{
			Version:        mcp.ServerVersion,
			MaxUploadBytes: h.maxUploadBytes,
			Timezone:       time.Local.String(),
		}
	}
	if caps.Version == "" {
		caps.Version = mcp.ServerVersion
	}
	if caps.MaxUploadBytes <= 0 {
		caps.MaxUploadBytes = h.maxUploadBytes
	}
	if caps.Timezone == "" {
		caps.Timezone = time.Local.String()
	}
	if h.localInferOps != nil {
		pst := h.localInferOps.PauseState()
		if caps.LocalInfer != nil {
			cloned := *caps.LocalInfer
			ApplyLocalInferPauseState(&cloned, pst)
			caps.LocalInfer = &cloned
		} else if pst.Paused {
			caps.LocalInfer = &LocalInferNodeStatus{
				Active:      caps.LocalInferActive,
				Online:      caps.LocalInferOnline,
				Paused:      true,
				PausedAt:    pst.PausedAt,
				PauseReason: pst.Reason,
			}
		}
	}
	return caps
}

func (h *Handler) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	caps := h.currentCapabilities()
	if caps.Budget == nil && h.appSvc != nil {
		if st, err := h.appSvc.GetUsageBudgetStatus(r.Context()); err == nil {
			caps.Budget = &st
		}
	}
	writeJSON(w, http.StatusOK, caps)
}

func (h *Handler) handleOpsStatus(w http.ResponseWriter, r *http.Request) {
	if r != nil && r.URL.Query().Get("probe") == "1" && h.localInferProbeFn != nil {
		h.localInferProbeFn(r.Context())
	}
	caps := h.currentCapabilities()
	node := caps.LocalInfer
	if node == nil {
		node = &LocalInferNodeStatus{
			Active: caps.LocalInferActive,
			Online: caps.LocalInferOnline,
		}
	}
	var budget *service.UsageBudgetStatus
	if h.appSvc != nil {
		if st, err := h.appSvc.GetUsageBudgetStatus(r.Context()); err == nil {
			budget = &st
		}
	}
	writeJSON(w, http.StatusOK, OpsStatus{
		ASRConfigured:     caps.ASRConfigured,
		ASRBackend:        caps.ASRBackend,
		VoiceprintEnabled: caps.VoiceprintEnabled,
		LocalInfer:        node,
		Budget:            budget,
	})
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

	// Enforce per-read idle timeout on the upload stream so stalled connections
	// cannot leak goroutines or .tmp files even when Server.ReadTimeout is 0.
	rc := http.NewResponseController(w)
	idleTimeout := h.uploadReadIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultUploadReadIdleTime
	}
	defer func() {
		_ = rc.SetReadDeadline(time.Time{})
	}()

	idleBody := &uploadIdleDeadlineReader{
		r:           r.Body,
		rc:          rc,
		idleTimeout: idleTimeout,
	}
	boundaryObs := newClosingBoundaryObserver(idleBody, params["boundary"])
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
				if idleBody.timedOut {
					writeError(w, http.StatusRequestTimeout, "upload read timed out")
					return
				}
				writeError(w, http.StatusRequestTimeout, "truncated multipart stream: missing closing boundary")
				return
			}
			break
		}
		if err != nil {
			status, msg := classifyUploadReadError(r.Context(), err, idleBody.timedOut, "failed reading multipart stream")
			writeError(w, status, msg)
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
				status, msg := classifyUploadReadError(r.Context(), readErr, idleBody.timedOut, "failed reading meta part")
				writeError(w, status, msg)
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
					status, msg := classifyUploadReadError(r.Context(), stageErr, idleBody.timedOut, "interrupted while reading uploaded audio stream")
					writeError(w, status, msg)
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
				status, msg := classifyUploadReadError(r.Context(), copyErr, idleBody.timedOut, "failed reading multipart part")
				writeError(w, status, msg)
				return
			}
		}
	}

	// Drain multipart epilogue so MaxBytesReader enforces maxUploadBytes over the full body.
	if _, drainErr := io.Copy(io.Discard, idleBody); drainErr != nil {
		idleBody.clearDeadline()
		status, msg := classifyUploadReadError(r.Context(), drainErr, idleBody.timedOut, "failed reading request body")
		writeError(w, status, msg)
		return
	}
	// Clear the upload read deadline as soon as the body is fully read/drained so
	// post-body validation, DB writes, and response writes never trip a stale read
	// timeout on net/http's keep-alive background reader.
	idleBody.clearDeadline()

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
		if audioErr, ok := errors.AsType[*ingest.AudioValidationError](err); ok {
			writeError(w, http.StatusUnprocessableEntity, audioErr.Error())
			return
		}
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

type uploadIdleDeadlineReader struct {
	r           io.Reader
	rc          *http.ResponseController
	idleTimeout time.Duration
	timedOut    bool
	eof         bool
}

func (u *uploadIdleDeadlineReader) clearDeadline() {
	if u.rc != nil {
		_ = u.rc.SetReadDeadline(time.Time{})
	}
}

func (u *uploadIdleDeadlineReader) Read(p []byte) (int, error) {
	if u.eof {
		return 0, io.EOF
	}
	if u.idleTimeout > 0 && u.rc != nil {
		_ = u.rc.SetReadDeadline(time.Now().Add(u.idleTimeout))
	}
	n, err := u.r.Read(p)
	if err != nil {
		if isTimeoutError(err) {
			u.timedOut = true
		}
		if errors.Is(err, io.EOF) {
			u.eof = true
			u.clearDeadline()
		}
	}
	return n, err
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// classifyUploadReadError guarantees stream read interruptions and idle timeouts
// return retryable 408/503 status codes (never 400 Bad Request, which clients
// treat as FailedPermanent).
func classifyUploadReadError(ctx context.Context, err error, timedOut bool, fallbackMsg string) (int, string) {
	if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
		return http.StatusRequestEntityTooLarge, "upload exceeds maximum allowed size"
	}
	if timedOut || isTimeoutError(err) {
		return http.StatusRequestTimeout, "upload read timed out"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && ctx.Err() != nil) {
		return http.StatusServiceUnavailable, "upload interrupted before completion"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, http.ErrBodyReadAfterClose) {
		return http.StatusRequestTimeout, fallbackMsg
	}
	if _, isRead := errors.AsType[*ingest.StreamReadError](err); isRead {
		return http.StatusRequestTimeout, fallbackMsg
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return http.StatusRequestTimeout, fallbackMsg
	}
	// Interrupted multipart headers/boundaries (e.g. unexpected EOF mid-header) are also retryable.
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "eof") || strings.Contains(lower, "timeout") || strings.Contains(lower, "reset") {
		return http.StatusRequestTimeout, fallbackMsg
	}
	return http.StatusRequestTimeout, fallbackMsg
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
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var limit int
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, service.MaxDraftsLimit)
	}
	sessionID := q.Get("session_id")
	status := q.Get("status")
	drafts, err := h.appSvc.ListDrafts(r.Context(), service.ListDraftsInput{
		SessionID: sessionID,
		Status:    status,
		Limit:     limit,
	})
	if err != nil {
		h.writeServiceError(w, "list drafts", err)
		return
	}
	total, err := h.appSvc.CountDrafts(r.Context(), sessionID, status)
	if err != nil {
		h.writeServiceError(w, "count drafts", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"drafts": drafts,
		"total":  total,
	})
}

func (h *Handler) handleCountDrafts(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	status := strings.TrimSpace(q.Get("status"))
	if status == "" && !q.Has("status") {
		status = "pending_review"
	}
	count, err := h.appSvc.CountDrafts(r.Context(), q.Get("session_id"), status)
	if err != nil {
		h.writeServiceError(w, "count drafts", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"count":  count,
		"status": status,
	})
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

func (h *Handler) handleListHotwordSuggestions(w http.ResponseWriter, r *http.Request) {
	items, err := h.appSvc.ListHotwordSuggestions(r.Context())
	if err != nil {
		h.writeServiceError(w, "list hotword suggestions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"suggestions": items})
}

func (h *Handler) handleDismissHotwordSuggestion(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		Term jsontext.Value `json:"term"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid dismiss suggestion body")
		return
	}
	if len(payload.Term) == 0 || payload.Term.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "term must be a string")
		return
	}
	var term string
	if err := json.Unmarshal(payload.Term, &term); err != nil {
		writeError(w, http.StatusBadRequest, "invalid term")
		return
	}
	if err := h.appSvc.DismissHotwordSuggestion(r.Context(), term); err != nil {
		h.writeServiceError(w, "dismiss hotword suggestion", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"dismissed": true, "term": strings.TrimSpace(term)})
}

func (h *Handler) handleDraftAudioPreview(w http.ResponseWriter, r *http.Request) {
	draftID := r.PathValue("draft_id")
	plan, err := h.appSvc.ResolveDraftAudioPreview(r.Context(), draftID)
	if err != nil {
		h.writeServiceError(w, "resolve draft audio preview", err)
		return
	}
	h.serveAudioPreviewWAV(w, r, plan, "draft_id", draftID)
}

func (h *Handler) handleSessionAudioPreview(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query parameters")
		return
	}
	rawStart := strings.TrimSpace(q.Get("start_ms"))
	rawEnd := strings.TrimSpace(q.Get("end_ms"))
	if rawStart == "" || rawEnd == "" {
		writeError(w, http.StatusBadRequest, "start_ms and end_ms are required")
		return
	}
	startMs, err := strconv.ParseInt(rawStart, 10, 64)
	if err != nil || startMs < 0 {
		writeError(w, http.StatusBadRequest, "start_ms must be a non-negative integer")
		return
	}
	endMs, err := strconv.ParseInt(rawEnd, 10, 64)
	if err != nil || endMs <= startMs {
		writeError(w, http.StatusBadRequest, "end_ms must be an integer greater than start_ms")
		return
	}
	speakerLabel := strings.TrimSpace(q.Get("speaker_label"))

	plan, err := h.appSvc.ResolveSessionAudioPreview(r.Context(), sessionID, speakerLabel, startMs, endMs)
	if err != nil {
		h.writeServiceError(w, "resolve session audio preview", err)
		return
	}
	h.serveAudioPreviewWAV(w, r, plan, "session_id", sessionID)
}

func (h *Handler) serveAudioPreviewWAV(w http.ResponseWriter, r *http.Request, plan service.DraftAudioPreviewPlan, logKey, logVal string) {
	archiveDir := h.archiveDir()
	if archiveDir == "" {
		writeError(w, http.StatusNotFound, "audio archive is not configured")
		return
	}
	absArchive, err := filepath.Abs(archiveDir)
	if err != nil {
		h.logger.Error("resolve archive dir for audio preview failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	dataDir := filepath.Dir(absArchive)

	tmpDir, err := os.MkdirTemp("", "heard-audio-preview-*")
	if err != nil {
		h.logger.Error("create audio preview temp dir failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	defer os.RemoveAll(tmpDir)

	clipCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	clipPath := filepath.Join(tmpDir, "preview.wav")
	if err := voiceprint.ExtractPreviewClipWAV(
		clipCtx,
		h.appSvc.FFmpegBin(),
		dataDir,
		plan.Session,
		plan.Assets,
		plan.SpeakerLabel,
		plan.Channel,
		plan.SampleStartMs,
		plan.SampleEndMs,
		clipPath,
	); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "audio file not found")
			return
		}
		h.logger.Warn("extract audio preview clip failed", logKey, logVal, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to extract representative audio preview")
		return
	}

	wavBytes, err := os.ReadFile(clipPath)
	if err != nil || len(wavBytes) <= 44 {
		h.logger.Warn("read extracted audio preview clip failed", logKey, logVal, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to read representative audio preview")
		return
	}

	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(responseWriteDeadline))
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Sample-Start-Ms", strconv.FormatInt(plan.SampleStartMs, 10))
	w.Header().Set("X-Sample-End-Ms", strconv.FormatInt(plan.SampleEndMs, 10))
	http.ServeContent(w, r, "preview.wav", time.Time{}, bytes.NewReader(wavBytes))
}

func (h *Handler) handleRerunSessionStage(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		Stage jsontext.Value `json:"stage"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid rerun request body")
		return
	}
	if len(payload.Stage) == 0 || payload.Stage.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "stage must be a string (correct, summarize, or embed)")
		return
	}
	var stage string
	if err := json.Unmarshal(payload.Stage, &stage); err != nil {
		writeError(w, http.StatusBadRequest, "invalid stage")
		return
	}
	job, err := h.appSvc.RerunSessionStage(r.Context(), sessionID, stage)
	if err != nil {
		h.writeServiceError(w, "rerun session stage", err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (h *Handler) archiveDir() string {
	var webDir string
	if h.webHandler != nil {
		webDir = h.webHandler.ArchiveDir()
	}
	return cmp.Or(h.webArchiveDir, webDir)
}

func (h *Handler) handleSearchMemories(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	queryText := strings.TrimSpace(q.Get("q"))
	if queryText == "" {
		writeError(w, http.StatusBadRequest, "q is required")
		return
	}

	limit := defaultSearchAPILimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, maxSearchAPILimit)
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

	out, err := h.appSvc.SearchMemories(r.Context(), service.SearchMemoriesInput{
		Query:             queryText,
		Date:              q.Get("date"),
		Timezone:          q.Get("timezone"),
		From:              q.Get("from"),
		To:                q.Get("to"),
		SourceType:        q.Get("source_type"),
		SourceApp:         q.Get("source_app"),
		Speaker:           q.Get("speaker"),
		Kind:              q.Get("kind"),
		IncludeNoise:      includeNoise,
		IncludeDuplicates: includeDuplicates,
		Limit:             limit,
	})
	if err != nil {
		h.writeServiceError(w, "search memories", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	raw, ok := readJSONObjectBody(w, r, maxSessionUpdateBodyBytes)
	if !ok {
		return
	}

	var keys map[string]jsontext.Value
	if err := json.Unmarshal(raw, &keys); err != nil {
		writeError(w, http.StatusBadRequest, "invalid session update body")
		return
	}
	for _, forbidden := range []string{"transcript", "transcript_segments", "segments", "raw_text", "text"} {
		if _, exists := keys[forbidden]; exists {
			writeError(w, http.StatusBadRequest, "raw transcript cannot be modified")
			return
		}
	}

	var payload struct {
		Title          jsontext.Value `json:"title"`
		Kind           jsontext.Value `json:"kind"`
		Tags           jsontext.Value `json:"tags"`
		Summary        jsontext.Value `json:"summary"`
		SummaryMD      jsontext.Value `json:"summary_md"`
		KeyConclusions jsontext.Value `json:"key_conclusions"`
		Undeduplicate  jsontext.Value `json:"undeduplicate"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid session update body")
		return
	}

	var in service.UpdateSessionInput

	if len(payload.Title) > 0 {
		if payload.Title.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "title must be a string")
			return
		}
		var v string
		if err := json.Unmarshal(payload.Title, &v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid title")
			return
		}
		in.Title = new(v)
	}

	if len(payload.Kind) > 0 {
		if payload.Kind.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "kind must be a string")
			return
		}
		var v string
		if err := json.Unmarshal(payload.Kind, &v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid kind")
			return
		}
		in.Kind = new(v)
	}

	if len(payload.Tags) > 0 {
		tags, errMsg := decodeStringArrayValue(payload.Tags, "tags")
		if errMsg != "" {
			writeError(w, http.StatusBadRequest, errMsg)
			return
		}
		in.Tags = new(tags)
	}

	if len(payload.Summary) > 0 && len(payload.SummaryMD) > 0 {
		writeError(w, http.StatusBadRequest, "specify either summary or summary_md, not both")
		return
	}
	if rawSummary := cmp.Or(string(payload.Summary), string(payload.SummaryMD)); rawSummary != "" {
		rawVal := jsontext.Value(rawSummary)
		if rawVal.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "summary must be a string")
			return
		}
		var v string
		if err := json.Unmarshal(rawVal, &v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid summary")
			return
		}
		in.Summary = new(v)
	}

	if len(payload.KeyConclusions) > 0 {
		kc, errMsg := decodeStringArrayValue(payload.KeyConclusions, "key_conclusions")
		if errMsg != "" {
			writeError(w, http.StatusBadRequest, errMsg)
			return
		}
		in.KeyConclusions = new(kc)
	}

	if len(payload.Undeduplicate) > 0 {
		if payload.Undeduplicate.Kind() != 't' && payload.Undeduplicate.Kind() != 'f' {
			writeError(w, http.StatusBadRequest, "undeduplicate must be a boolean")
			return
		}
		var v bool
		if err := json.Unmarshal(payload.Undeduplicate, &v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid undeduplicate")
			return
		}
		in.Undeduplicate = new(v)
	}

	out, err := h.appSvc.UpdateSession(r.Context(), sessionID, in)
	if err != nil {
		h.writeServiceError(w, "update session", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleRenameSessionSpeaker(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	speakerLabel := r.PathValue("speaker_label")

	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		DisplayName jsontext.Value `json:"display_name"`
		SpeakerID   jsontext.Value `json:"speaker_id"`
		MarkSelf    jsontext.Value `json:"mark_self"`
		Unbind      jsontext.Value `json:"unbind"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid speaker rename body")
		return
	}

	var in service.AssignSpeakerInput
	if len(payload.DisplayName) > 0 {
		if payload.DisplayName.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "display_name must be a string")
			return
		}
		if err := json.Unmarshal(payload.DisplayName, &in.DisplayName); err != nil {
			writeError(w, http.StatusBadRequest, "invalid display_name")
			return
		}
	}
	if len(payload.SpeakerID) > 0 {
		if payload.SpeakerID.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "speaker_id must be a string")
			return
		}
		if err := json.Unmarshal(payload.SpeakerID, &in.SpeakerID); err != nil {
			writeError(w, http.StatusBadRequest, "invalid speaker_id")
			return
		}
	}
	if len(payload.MarkSelf) > 0 {
		if payload.MarkSelf.Kind() != 't' && payload.MarkSelf.Kind() != 'f' {
			writeError(w, http.StatusBadRequest, "mark_self must be a boolean")
			return
		}
		if err := json.Unmarshal(payload.MarkSelf, &in.MarkSelf); err != nil {
			writeError(w, http.StatusBadRequest, "invalid mark_self")
			return
		}
	}
	if len(payload.Unbind) > 0 {
		if payload.Unbind.Kind() != 't' && payload.Unbind.Kind() != 'f' {
			writeError(w, http.StatusBadRequest, "unbind must be a boolean")
			return
		}
		if err := json.Unmarshal(payload.Unbind, &in.Unbind); err != nil {
			writeError(w, http.StatusBadRequest, "invalid unbind")
			return
		}
	}

	out, err := h.appSvc.AssignSessionSpeaker(r.Context(), sessionID, speakerLabel, in)
	if err != nil {
		h.writeServiceError(w, "assign session speaker", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleBatchReviewDrafts(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		DraftIDs jsontext.Value `json:"draft_ids"`
		Action   jsontext.Value `json:"action"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid batch review body")
		return
	}
	if len(payload.DraftIDs) == 0 {
		writeError(w, http.StatusBadRequest, "draft_ids is required")
		return
	}
	draftIDs, errMsg := decodeStringArrayValue(payload.DraftIDs, "draft_ids")
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}
	if len(payload.Action) == 0 || payload.Action.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "action must be a string (approve or reject)")
		return
	}
	var action string
	if err := json.Unmarshal(payload.Action, &action); err != nil {
		writeError(w, http.StatusBadRequest, "invalid action")
		return
	}

	out, err := h.appSvc.BatchReviewDrafts(r.Context(), service.BatchReviewDraftsInput{
		DraftIDs: draftIDs,
		Action:   action,
	})
	if err != nil {
		h.writeServiceError(w, "batch review drafts", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListSpeakers(w http.ResponseWriter, r *http.Request) {
	speakers, err := h.appSvc.ListSpeakers(r.Context())
	if err != nil {
		h.writeServiceError(w, "list speakers", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"speakers": speakers})
}

func (h *Handler) handleUpdateSpeaker(w http.ResponseWriter, r *http.Request) {
	speakerID := r.PathValue("speaker_id")
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		DisplayName jsontext.Value `json:"display_name"`
		Notes       jsontext.Value `json:"notes"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid speaker update body")
		return
	}
	var in service.UpdateSpeakerInput
	if len(payload.DisplayName) > 0 {
		if payload.DisplayName.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "display_name must be a string")
			return
		}
		var v string
		if err := json.Unmarshal(payload.DisplayName, &v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid display_name")
			return
		}
		in.DisplayName = new(v)
	}
	if len(payload.Notes) > 0 {
		if payload.Notes.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "notes must be a string")
			return
		}
		var v string
		if err := json.Unmarshal(payload.Notes, &v); err != nil {
			writeError(w, http.StatusBadRequest, "invalid notes")
			return
		}
		in.Notes = new(v)
	}
	out, err := h.appSvc.UpdateSpeaker(r.Context(), speakerID, in)
	if err != nil {
		h.writeServiceError(w, "update speaker", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleMergeSpeakers(w http.ResponseWriter, r *http.Request) {
	targetID := r.PathValue("speaker_id")
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		SourceSpeakerID jsontext.Value `json:"source_speaker_id"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid speaker merge body")
		return
	}
	if len(payload.SourceSpeakerID) == 0 || payload.SourceSpeakerID.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "source_speaker_id must be a non-empty string")
		return
	}
	var sourceID string
	if err := json.Unmarshal(payload.SourceSpeakerID, &sourceID); err != nil {
		writeError(w, http.StatusBadRequest, "invalid source_speaker_id")
		return
	}
	out, err := h.appSvc.MergeSpeakers(r.Context(), targetID, sourceID)
	if err != nil {
		h.writeServiceError(w, "merge speakers", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListSpeakerEmbeddings(w http.ResponseWriter, r *http.Request) {
	speakerID := r.PathValue("speaker_id")
	items, err := h.appSvc.ListSpeakerEmbeddings(r.Context(), speakerID)
	if err != nil {
		h.writeServiceError(w, "list speaker embeddings", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"embeddings": items})
}

func (h *Handler) handleDeleteVoiceprintEmbedding(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	embeddingID := r.PathValue("embedding_id")
	out, err := h.appSvc.DeleteVoiceprintEmbedding(r.Context(), embeddingID)
	if err != nil {
		h.writeServiceError(w, "delete voiceprint embedding", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListVoiceprintClusters(w http.ResponseWriter, r *http.Request) {
	out, err := h.appSvc.ListUnmatchedVoiceprintClusters(r.Context())
	if err != nil {
		h.writeServiceError(w, "list voiceprint clusters", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleVoiceprintStatus(w http.ResponseWriter, r *http.Request) {
	out, err := h.appSvc.GetVoiceprintStatus(r.Context())
	if err != nil {
		h.writeServiceError(w, "get voiceprint status", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleVoiceprintBackfill(w http.ResponseWriter, r *http.Request) {
	var force bool
	if r.Body != nil {
		if r.ContentLength > maxDraftActionBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxDraftActionBodyBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
				writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
				return
			}
			writeError(w, http.StatusBadRequest, "failed reading request body")
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 {
			if trimmed[0] != '{' {
				writeError(w, http.StatusBadRequest, "request body must be a JSON object")
				return
			}
			var payload struct {
				Force jsontext.Value `json:"force"`
			}
			if err := json.Unmarshal(trimmed, &payload, json.RejectUnknownMembers(true)); err != nil {
				writeError(w, http.StatusBadRequest, "invalid voiceprint backfill body")
				return
			}
			if len(payload.Force) > 0 {
				if payload.Force.Kind() != 't' && payload.Force.Kind() != 'f' {
					writeError(w, http.StatusBadRequest, "force must be a boolean")
					return
				}
				if err := json.Unmarshal(payload.Force, &force); err != nil {
					writeError(w, http.StatusBadRequest, "invalid force field")
					return
				}
			}
		}
	}
	out, err := h.appSvc.TriggerVoiceprintBackfill(r.Context(), force)
	if err != nil {
		h.writeServiceError(w, "trigger voiceprint backfill", err)
		return
	}
	if out.EnqueuedCount > 0 && h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleEmbeddingStatus(w http.ResponseWriter, r *http.Request) {
	out, err := h.appSvc.GetEmbeddingStatus(r.Context())
	if err != nil {
		h.writeServiceError(w, "get embedding status", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleEmbeddingBackfill(w http.ResponseWriter, r *http.Request) {
	var force bool
	if r.Body != nil {
		if r.ContentLength > maxDraftActionBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxDraftActionBodyBytes)
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
				writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
				return
			}
			writeError(w, http.StatusBadRequest, "failed reading request body")
			return
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 {
			if trimmed[0] != '{' {
				writeError(w, http.StatusBadRequest, "request body must be a JSON object")
				return
			}
			var payload struct {
				Force jsontext.Value `json:"force"`
			}
			if err := json.Unmarshal(trimmed, &payload, json.RejectUnknownMembers(true)); err != nil {
				writeError(w, http.StatusBadRequest, "invalid embedding backfill body")
				return
			}
			if len(payload.Force) > 0 {
				if payload.Force.Kind() != 't' && payload.Force.Kind() != 'f' {
					writeError(w, http.StatusBadRequest, "force must be a boolean")
					return
				}
				if err := json.Unmarshal(payload.Force, &force); err != nil {
					writeError(w, http.StatusBadRequest, "invalid force field")
					return
				}
			}
		}
	}
	out, err := h.appSvc.TriggerEmbeddingBackfill(r.Context(), force)
	if err != nil {
		h.writeServiceError(w, "trigger embedding backfill", err)
		return
	}
	if out.EnqueuedCount > 0 && h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	sessionID := r.PathValue("session_id")
	out, err := h.appSvc.DeleteSession(r.Context(), sessionID, h.archiveDir())
	if err != nil {
		h.writeServiceError(w, "delete session", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListJobs(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var limit int
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, db.MaxJobsListLimit)
	}
	jobs, err := h.appSvc.ListJobs(r.Context(), service.ListJobsInput{
		Status: q.Get("status"),
		Limit:  limit,
	})
	if err != nil {
		h.writeServiceError(w, "list jobs", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": jobs})
}

func (h *Handler) handleRetryJob(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	jobID := r.PathValue("job_id")
	job, err := h.appSvc.RetryJob(r.Context(), jobID)
	if err != nil {
		h.writeServiceError(w, "retry job", err)
		return
	}
	if h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, job)
}

func (h *Handler) handleCancelJob(w http.ResponseWriter, r *http.Request) {
	reason, ok := decodeOptionalReasonBody(w, r)
	if !ok {
		return
	}
	jobID := r.PathValue("job_id")
	job, err := h.appSvc.CancelJob(r.Context(), jobID, reason)
	if err != nil {
		h.writeServiceError(w, "cancel job", err)
		return
	}
	if job.CancelledLeaseToken != "" && h.jobsCancelFn != nil {
		h.jobsCancelFn(db.CancelledJobLease{
			JobID:      job.JobID,
			LeaseToken: job.CancelledLeaseToken,
		})
	}
	if h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, job)
}

func (h *Handler) handleSkipSession(w http.ResponseWriter, r *http.Request) {
	reason, ok := decodeOptionalReasonBody(w, r)
	if !ok {
		return
	}
	sessionID := r.PathValue("session_id")
	out, err := h.appSvc.SkipSession(r.Context(), sessionID, reason)
	if err != nil {
		h.writeServiceError(w, "skip session", err)
		return
	}
	if len(out.CancelledLeases) > 0 && h.jobsCancelFn != nil {
		h.jobsCancelFn(out.CancelledLeases...)
	}
	if h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleRetryAllFailedJobs(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	out, err := h.appSvc.RetryAllFailedJobs(r.Context())
	if err != nil {
		h.writeServiceError(w, "retry all failed jobs", err)
		return
	}
	if out.RetriedCount > 0 && h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListRawRecordings(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var limit int
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, db.MaxJobsListLimit)
	}
	items, err := h.appSvc.ListRawRecordings(r.Context(), service.ListRawRecordingsInput{
		Status:     q.Get("status"),
		Limit:      limit,
		ArchiveDir: h.archiveDir(),
	})
	if err != nil {
		h.writeServiceError(w, "list raw recordings", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"raw_recordings": items})
}

func (h *Handler) handleResliceRawRecording(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	rawID := r.PathValue("raw_recording_id")
	out, err := h.appSvc.ResliceRawRecording(r.Context(), rawID, h.archiveDir())
	if err != nil {
		h.writeServiceError(w, "reslice raw recording", err)
		return
	}
	if len(out.CancelledLeases) > 0 && h.jobsCancelFn != nil {
		h.jobsCancelFn(out.CancelledLeases...)
	}
	if h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
}

const maxInboxFailedErrBytes = 16 << 10

var (
	errInvalidInboxFailedFilename = errors.New("invalid inbox failed filename")
	errUnsafeInboxFailedTarget    = errors.New("unsafe inbox failed target")
)

type InboxFailedItem struct {
	Path         string `json:"path"`
	Name         string `json:"name"`
	Subdir       string `json:"subdir,omitempty"`
	ByteSize     int64  `json:"byte_size"`
	ModifiedAt   string `json:"modified_at"`
	HasSidecar   bool   `json:"has_sidecar,omitzero"`
	ErrorMessage string `json:"error_message,omitempty"`
}

type InboxFailedDeleteResult struct {
	Deleted           bool     `json:"deleted"`
	Filename          string   `json:"filename"`
	Subdir            string   `json:"subdir,omitempty"`
	RemovedCompanions []string `json:"removed_companions,omitempty"`
}

type InboxFailedRetryResult struct {
	Retried  bool   `json:"retried"`
	Filename string `json:"filename"`
	Subdir   string `json:"subdir,omitempty"`
	DestPath string `json:"dest_path"`
}

func (h *Handler) handleListInboxFailed(w http.ResponseWriter, _ *http.Request) {
	if h.inboxDir == "" {
		writeJSON(w, http.StatusOK, map[string]any{"items": []InboxFailedItem{}})
		return
	}
	items, err := listFailedInboxItems(h.inboxDir)
	if err != nil {
		h.logger.Error("list inbox/.failed items failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handleDeleteInboxFailed(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	filename, subdir, ok := parseInboxFailedTargetParams(w, r)
	if !ok {
		return
	}
	if h.inboxDir == "" {
		writeError(w, http.StatusNotFound, "failed inbox file not found")
		return
	}
	res, err := deleteFailedInboxItem(h.inboxDir, subdir, filename)
	if err != nil {
		switch {
		case errors.Is(err, errInvalidInboxFailedFilename), errors.Is(err, errUnsafeInboxFailedTarget):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, "failed inbox file not found")
		default:
			h.logger.Error("delete inbox/.failed item failed", "filename", filename, "subdir", subdir, "err", err)
			writeError(w, http.StatusInternalServerError, "internal server error")
		}
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleRetryInboxFailed(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	filename, subdir, ok := parseInboxFailedTargetParams(w, r)
	if !ok {
		return
	}
	if h.inboxDir == "" {
		writeError(w, http.StatusNotFound, "failed inbox file not found")
		return
	}
	res, err := retryFailedInboxItem(h.inboxDir, subdir, filename)
	if err != nil {
		switch {
		case errors.Is(err, errInvalidInboxFailedFilename), errors.Is(err, errUnsafeInboxFailedTarget):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, os.ErrNotExist):
			writeError(w, http.StatusNotFound, "failed inbox file not found")
		default:
			h.logger.Error("retry inbox/.failed item failed", "filename", filename, "subdir", subdir, "err", err)
			writeError(w, http.StatusInternalServerError, "internal server error")
		}
		return
	}
	if h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, res)
}

func parseInboxFailedTargetParams(w http.ResponseWriter, r *http.Request) (filename, subdir string, ok bool) {
	rawPath := r.URL.RawPath
	if rawPath != "" {
		lowerRaw := strings.ToLower(rawPath)
		if strings.Contains(lowerRaw, "%2f") || strings.Contains(lowerRaw, "%5c") || strings.Contains(lowerRaw, "%00") {
			writeError(w, http.StatusBadRequest, "invalid filename: path separators and null bytes are not allowed")
			return "", "", false
		}
	}

	filename = r.PathValue("filename")
	if err := validateInboxFailedFilename(filename); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", "", false
	}

	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return "", "", false
	}
	subdir = strings.TrimSpace(q.Get("subdir"))
	if subdir != "" && subdir != "plaud" && subdir != "anker" {
		writeError(w, http.StatusBadRequest, "invalid subdir (expected empty, plaud, or anker)")
		return "", "", false
	}
	return filename, subdir, true
}

func validateInboxFailedFilename(name string) error {
	if name == "" || strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: filename is required", errInvalidInboxFailedFilename)
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") {
		return fmt.Errorf("%w: hidden or relative filename is not allowed", errInvalidInboxFailedFilename)
	}
	if strings.ContainsAny(name, "/\\\x00") || strings.Contains(name, "..") {
		return fmt.Errorf("%w: path traversal characters are not allowed", errInvalidInboxFailedFilename)
	}
	if filepath.Base(name) != name || path.Clean(name) != name {
		return fmt.Errorf("%w: filename must be a single path segment", errInvalidInboxFailedFilename)
	}
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".err") || strings.HasSuffix(lower, ".meta.json") {
		return fmt.Errorf("%w: companion .err and .meta.json files cannot be targeted directly", errInvalidInboxFailedFilename)
	}
	return nil
}

func isInboxFailedCompanion(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, ".meta.json") || strings.HasSuffix(lower, ".err")
}

func readInboxFailedErrSummary(dirRoot *os.Root, errName string) string {
	info, err := dirRoot.Lstat(errName)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return ""
	}
	f, err := dirRoot.Open(errName)
	if err != nil {
		return ""
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxInboxFailedErrBytes))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func scanFailedSubdir(dirRoot *os.Root, subdir string) []InboxFailedItem {
	f, err := dirRoot.Open(".")
	if err != nil {
		return nil
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return nil
	}
	sidecars := make(map[string]bool)
	errFiles := make(map[string]bool)
	type rawEntry struct {
		name string
		info os.FileInfo
	}
	var regulars []rawEntry
	var items []InboxFailedItem

	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, lstatErr := dirRoot.Lstat(name)
		if lstatErr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() && subdir == "" {
			if subRoot, openErr := dirRoot.OpenRoot(name); openErr == nil {
				items = append(items, scanFailedSubdir(subRoot, name)...)
				_ = subRoot.Close()
			}
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		lower := strings.ToLower(name)
		if strings.HasSuffix(lower, ".meta.json") {
			sidecars[name] = true
			continue
		}
		if strings.HasSuffix(lower, ".err") {
			errFiles[name] = true
			continue
		}
		regulars = append(regulars, rawEntry{name: name, info: info})
	}

	for _, reg := range regulars {
		stem := strings.TrimSuffix(reg.name, filepath.Ext(reg.name))
		hasSC := sidecars[reg.name+".meta.json"] || sidecars[stem+".meta.json"]
		var errMsg string
		if errFiles[reg.name+".err"] {
			errMsg = readInboxFailedErrSummary(dirRoot, reg.name+".err")
		} else if errFiles[stem+".err"] {
			errMsg = readInboxFailedErrSummary(dirRoot, stem+".err")
		}
		itemPath := reg.name
		if subdir != "" {
			itemPath = path.Join(subdir, reg.name)
		}
		items = append(items, InboxFailedItem{
			Path:         itemPath,
			Name:         reg.name,
			Subdir:       subdir,
			ByteSize:     reg.info.Size(),
			ModifiedAt:   reg.info.ModTime().UTC().Format(time.RFC3339),
			HasSidecar:   hasSC,
			ErrorMessage: errMsg,
		})
	}
	return items
}

func listFailedInboxItems(inboxDir string) ([]InboxFailedItem, error) {
	absInbox, err := filepath.Abs(inboxDir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(absInbox)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []InboxFailedItem{}, nil
		}
		return nil, err
	}
	defer root.Close()

	failedInfo, err := root.Lstat(".failed")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []InboxFailedItem{}, nil
		}
		return nil, err
	}
	if !failedInfo.IsDir() || failedInfo.Mode()&os.ModeSymlink != 0 {
		return []InboxFailedItem{}, nil
	}
	failedRoot, err := root.OpenRoot(".failed")
	if err != nil {
		return nil, err
	}
	defer failedRoot.Close()

	items := scanFailedSubdir(failedRoot, "")
	if items == nil {
		items = []InboxFailedItem{}
	}

	slices.SortFunc(items, func(a, b InboxFailedItem) int {
		if c := cmp.Compare(b.ModifiedAt, a.ModifiedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})
	return items, nil
}

func openFailedInboxTargetDir(inboxDir, subdir string) (root *os.Root, failedRoot *os.Root, dirRoot *os.Root, cleanup func(), err error) {
	absInbox, err := filepath.Abs(inboxDir)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	root, err = os.OpenRoot(absInbox)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	failedInfo, err := root.Lstat(".failed")
	if err != nil {
		_ = root.Close()
		return nil, nil, nil, nil, err
	}
	if failedInfo.Mode()&os.ModeSymlink != 0 || !failedInfo.IsDir() {
		_ = root.Close()
		return nil, nil, nil, nil, fmt.Errorf("%w: .failed is not a real directory", errUnsafeInboxFailedTarget)
	}
	failedRoot, err = root.OpenRoot(".failed")
	if err != nil {
		_ = root.Close()
		return nil, nil, nil, nil, err
	}
	if subdir == "" {
		return root, failedRoot, failedRoot, func() {
			_ = failedRoot.Close()
			_ = root.Close()
		}, nil
	}
	subInfo, err := failedRoot.Lstat(subdir)
	if err != nil {
		_ = failedRoot.Close()
		_ = root.Close()
		return nil, nil, nil, nil, err
	}
	if subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
		_ = failedRoot.Close()
		_ = root.Close()
		return nil, nil, nil, nil, fmt.Errorf("%w: subdir is not a real directory", errUnsafeInboxFailedTarget)
	}
	dirRoot, err = failedRoot.OpenRoot(subdir)
	if err != nil {
		_ = failedRoot.Close()
		_ = root.Close()
		return nil, nil, nil, nil, err
	}
	return root, failedRoot, dirRoot, func() {
		_ = dirRoot.Close()
		_ = failedRoot.Close()
		_ = root.Close()
	}, nil
}

func stemHasOtherAudioInDir(dirRoot *os.Root, targetFilename, stem string) bool {
	f, err := dirRoot.Open(".")
	if err != nil {
		return true
	}
	entries, err := f.ReadDir(-1)
	_ = f.Close()
	if err != nil {
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == targetFilename || strings.HasPrefix(name, ".") || isInboxFailedCompanion(name) {
			continue
		}
		otherStem := strings.TrimSuffix(name, filepath.Ext(name))
		if otherStem == stem {
			return true
		}
	}
	return false
}

func removeRegularCompanion(dirRoot *os.Root, name string) bool {
	info, err := dirRoot.Lstat(name)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false
	}
	return dirRoot.Remove(name) == nil
}

func deleteFailedInboxItem(inboxDir, subdir, filename string) (InboxFailedDeleteResult, error) {
	if err := validateInboxFailedFilename(filename); err != nil {
		return InboxFailedDeleteResult{}, err
	}
	_, _, dirRoot, cleanup, err := openFailedInboxTargetDir(inboxDir, subdir)
	if err != nil {
		return InboxFailedDeleteResult{}, err
	}
	defer cleanup()

	info, err := dirRoot.Lstat(filename)
	if err != nil {
		return InboxFailedDeleteResult{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return InboxFailedDeleteResult{}, fmt.Errorf("%w: target must be a regular non-symlink file", errUnsafeInboxFailedTarget)
	}

	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	sharedStem := stemHasOtherAudioInDir(dirRoot, filename, stem)

	if err := dirRoot.Remove(filename); err != nil {
		return InboxFailedDeleteResult{}, err
	}

	var removedCompanions []string
	for _, directComp := range []string{filename + ".err", filename + ".meta.json"} {
		if removeRegularCompanion(dirRoot, directComp) {
			removedCompanions = append(removedCompanions, directComp)
		}
	}
	if !sharedStem {
		for _, stemComp := range []string{stem + ".err", stem + ".meta.json"} {
			if stemComp == filename+".err" || stemComp == filename+".meta.json" {
				continue
			}
			if removeRegularCompanion(dirRoot, stemComp) {
				removedCompanions = append(removedCompanions, stemComp)
			}
		}
	}

	return InboxFailedDeleteResult{
		Deleted:           true,
		Filename:          filename,
		Subdir:            subdir,
		RemovedCompanions: removedCompanions,
	}, nil
}

func retryFailedInboxItem(inboxDir, subdir, filename string) (InboxFailedRetryResult, error) {
	if err := validateInboxFailedFilename(filename); err != nil {
		return InboxFailedRetryResult{}, err
	}
	root, _, dirRoot, cleanup, err := openFailedInboxTargetDir(inboxDir, subdir)
	if err != nil {
		return InboxFailedRetryResult{}, err
	}
	defer cleanup()

	info, err := dirRoot.Lstat(filename)
	if err != nil {
		return InboxFailedRetryResult{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return InboxFailedRetryResult{}, fmt.Errorf("%w: target must be a regular non-symlink file", errUnsafeInboxFailedTarget)
	}

	if subdir != "" {
		if subInfo, statErr := root.Lstat(subdir); statErr == nil {
			if subInfo.Mode()&os.ModeSymlink != 0 || !subInfo.IsDir() {
				return InboxFailedRetryResult{}, fmt.Errorf("%w: destination subdir is not a real directory", errUnsafeInboxFailedTarget)
			}
		} else if errors.Is(statErr, os.ErrNotExist) {
			if mkErr := root.Mkdir(subdir, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return InboxFailedRetryResult{}, mkErr
			}
		} else {
			return InboxFailedRetryResult{}, statErr
		}
	}

	ext := filepath.Ext(filename)
	stem := strings.TrimSuffix(filename, ext)
	// Conservative safeguard: only claim stem-only companions when no other audio in .failed shares the stem.
	sharedStem := stemHasOtherAudioInDir(dirRoot, filename, stem)

	// Locate optional regular non-symlink sidecar to move alongside audio.
	var srcSidecarName string
	var sidecarIsDirect bool
	if scInfo, scErr := dirRoot.Lstat(filename + ".meta.json"); scErr == nil && scInfo.Mode()&os.ModeSymlink == 0 && scInfo.Mode().IsRegular() {
		srcSidecarName = filename + ".meta.json"
		sidecarIsDirect = true
	} else if !sharedStem {
		if scInfo, scErr := dirRoot.Lstat(stem + ".meta.json"); scErr == nil && scInfo.Mode()&os.ModeSymlink == 0 && scInfo.Mode().IsRegular() {
			srcSidecarName = stem + ".meta.json"
		}
	}

	// Pick non-colliding destination pair inside inbox (or inbox/<subdir>),
	// reserving byte budget for companion ".meta.json" within POSIX 255-byte name limits.
	const posixMaxFilenameBytes = 255
	const sidecarSuffix = ".meta.json"

	buildRel := func(prefix, name string) string {
		if prefix == "" {
			return name
		}
		return path.Join(prefix, name)
	}
	sidecarForAudio := func(audioName string) string {
		if srcSidecarName == "" {
			return ""
		}
		if sidecarIsDirect {
			return audioName + sidecarSuffix
		}
		return strings.TrimSuffix(audioName, filepath.Ext(audioName)) + sidecarSuffix
	}
	pairAvailable := func(candAudio string) (string, string, bool) {
		if len(candAudio) == 0 || len(candAudio) > posixMaxFilenameBytes {
			return "", "", false
		}
		candSidecar := sidecarForAudio(candAudio)
		if candSidecar != "" && len(candSidecar) > posixMaxFilenameBytes {
			return "", "", false
		}
		candAudioRel := buildRel(subdir, candAudio)
		if _, err := root.Lstat(candAudioRel); !errors.Is(err, os.ErrNotExist) {
			return "", "", false
		}
		candSidecarRel := ""
		if candSidecar != "" {
			candSidecarRel = buildRel(subdir, candSidecar)
			if _, err := root.Lstat(candSidecarRel); !errors.Is(err, os.ErrNotExist) {
				return "", "", false
			}
		}
		return candAudioRel, candSidecarRel, true
	}

	srcPrefix := ".failed"
	if subdir != "" {
		srcPrefix = path.Join(".failed", subdir)
	}

	dstRel, dstSidecarRel, foundSlot := pairAvailable(filename)
	if !foundSlot {
		ts := time.Now().UTC().UnixMilli()
		for i := range 100 {
			suffix := fmt.Sprintf("-retry-%d", ts+int64(i))
			reserved := len(suffix) + len(ext)
			if srcSidecarName != "" {
				if sidecarIsDirect {
					reserved += len(sidecarSuffix)
				} else {
					reserved = len(suffix) + max(len(ext), len(sidecarSuffix))
				}
			}
			maxStemBytes := posixMaxFilenameBytes - reserved
			if maxStemBytes < 1 {
				break
			}
			trimmedStem := truncateUTF8MaxBytes(stem, maxStemBytes)
			if trimmedStem == "" {
				trimmedStem = "audio"
			}
			cand := trimmedStem + suffix + ext
			if aRel, sRel, ok := pairAvailable(cand); ok {
				dstRel = aRel
				dstSidecarRel = sRel
				foundSlot = true
				break
			}
		}
	}
	if !foundSlot {
		return InboxFailedRetryResult{}, fmt.Errorf("%w: destination filename already exists", errUnsafeInboxFailedTarget)
	}

	srcRel := buildRel(srcPrefix, filename)
	srcSidecarRel := ""
	if srcSidecarName != "" {
		srcSidecarRel = buildRel(srcPrefix, srcSidecarName)
		// Publish companion sidecar first so the inbox watcher never observes audio without its metadata.
		if err := root.Rename(srcSidecarRel, dstSidecarRel); err != nil {
			return InboxFailedRetryResult{}, fmt.Errorf("move companion sidecar: %w", err)
		}
	}

	if err := root.Rename(srcRel, dstRel); err != nil {
		if srcSidecarRel != "" {
			_ = root.Rename(dstSidecarRel, srcSidecarRel)
		}
		return InboxFailedRetryResult{}, err
	}

	// Safely remove old .err companion file(s) so stale diagnostics never linger.
	_ = removeRegularCompanion(dirRoot, filename+".err")
	if !sharedStem && stem+".err" != filename+".err" {
		_ = removeRegularCompanion(dirRoot, stem+".err")
	}

	return InboxFailedRetryResult{
		Retried:  true,
		Filename: filename,
		Subdir:   subdir,
		DestPath: dstRel,
	}, nil
}

func truncateUTF8MaxBytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func (h *Handler) handleGetStorageBreakdown(w http.ResponseWriter, r *http.Request) {
	out, err := h.appSvc.GetStorageBreakdown(r.Context(), h.archiveDir())
	if err != nil {
		h.writeServiceError(w, "get storage breakdown", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handlePruneStorage(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		Categories    jsontext.Value `json:"categories"`
		OlderThanDays jsontext.Value `json:"older_than_days"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid storage prune body")
		return
	}
	if len(payload.Categories) == 0 {
		writeError(w, http.StatusBadRequest, "categories is required")
		return
	}
	cats, errMsg := decodeStringArrayValue(payload.Categories, "categories")
	if errMsg != "" {
		writeError(w, http.StatusBadRequest, errMsg)
		return
	}
	var olderThanDays int
	if len(payload.OlderThanDays) > 0 {
		if payload.OlderThanDays.Kind() != '0' {
			writeError(w, http.StatusBadRequest, "older_than_days must be a non-negative integer")
			return
		}
		if err := json.Unmarshal(payload.OlderThanDays, &olderThanDays); err != nil || olderThanDays < 0 {
			writeError(w, http.StatusBadRequest, "older_than_days must be a non-negative integer")
			return
		}
	}

	out, err := h.appSvc.PruneStorage(r.Context(), h.archiveDir(), service.PruneStorageInput{
		Categories:    cats,
		OlderThanDays: olderThanDays,
	})
	if err != nil {
		h.writeServiceError(w, "prune storage", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleListBackups(w http.ResponseWriter, r *http.Request) {
	backups, err := h.appSvc.ListBackups(r.Context(), "")
	if err != nil {
		h.writeServiceError(w, "list backups", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"backups": backups})
}

func (h *Handler) handleCreateBackup(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	out, err := h.appSvc.CreateBackup(r.Context(), "", h.appSvc.DefaultBackupKeepCount())
	if err != nil {
		h.writeServiceError(w, "create backup", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func readJSONObjectBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return nil, false
	}
	if r.ContentLength > maxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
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
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return nil, false
	}
	return trimmed, true
}

func decodeStringArrayValue(raw jsontext.Value, field string) ([]string, string) {
	if raw.Kind() != '[' {
		return nil, field + " must be an array of strings"
	}
	var elems []jsontext.Value
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, "invalid " + field + " array"
	}
	out := make([]string, len(elems))
	for i, elem := range elems {
		if elem.Kind() != '"' {
			return nil, field + " elements must be strings"
		}
		if err := json.Unmarshal(elem, &out[i]); err != nil {
			return nil, "invalid " + field + " element"
		}
	}
	return out, ""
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

func (h *Handler) handlePullSyncListItems(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.PathValue("source"))
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var limit int
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		n, err := strconv.Atoi(rawLimit)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, db.MaxJobsListLimit)
	}
	items, err := h.pullSync.ListItems(r.Context(), source, q.Get("status"), limit)
	if err != nil {
		if errors.Is(err, pullsync.ErrUnknownSource) {
			writeError(w, http.StatusNotFound, "unknown pullsync source")
			return
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		h.logger.Error("list pullsync items failed", "source", source, "err", h.pullSync.SanitizeError(err))
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Handler) handlePullSyncClearTombstones(w http.ResponseWriter, r *http.Request) {
	source := strings.TrimSpace(r.PathValue("source"))
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	var resetCursor bool
	if rawReset := strings.TrimSpace(q.Get("reset_cursor")); rawReset != "" {
		parsed, parseErr := strconv.ParseBool(rawReset)
		if parseErr != nil {
			writeError(w, http.StatusBadRequest, "reset_cursor must be a boolean")
			return
		}
		resetCursor = parsed
	}
	res, err := h.pullSync.ClearTombstones(r.Context(), source, q.Get("external_id"), q.Get("status"), resetCursor)
	if err != nil {
		if errors.Is(err, pullsync.ErrUnknownSource) {
			writeError(w, http.StatusNotFound, "unknown pullsync source")
			return
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			writeError(w, http.StatusBadRequest, valErr.Error())
			return
		}
		h.logger.Error("clear pullsync tombstones failed", "source", source, "err", h.pullSync.SanitizeError(err))
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	writeJSON(w, http.StatusOK, res)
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
	trimmed, ok := readJSONObjectBody(w, r, maxHotwordsBodyBytes)
	if !ok {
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

func decodeOptionalReasonBody(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Body == nil {
		return "", true
	}
	if r.ContentLength > maxDraftActionBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return "", false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDraftActionBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return "", false
		}
		writeError(w, http.StatusBadRequest, "failed reading request body")
		return "", false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", true
	}
	if trimmed[0] != '{' {
		writeError(w, http.StatusBadRequest, "request body must be empty or a JSON object")
		return "", false
	}
	var payload struct {
		Reason jsontext.Value `json:"reason"`
	}
	if err := json.Unmarshal(trimmed, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return "", false
	}
	if len(payload.Reason) == 0 {
		return "", true
	}
	if payload.Reason.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "reason must be a string")
		return "", false
	}
	var reason string
	if err := json.Unmarshal(payload.Reason, &reason); err != nil {
		writeError(w, http.StatusBadRequest, "invalid reason")
		return "", false
	}
	return reason, true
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
	if codedErr, ok := errors.AsType[*service.CodedError](err); ok {
		status := codedErr.Status
		if status <= 0 {
			status = http.StatusBadRequest
		}
		msg := cmp.Or(strings.TrimSpace(codedErr.Message), codedErr.Error())
		writeJSON(w, status, map[string]string{
			"error": msg,
			"code":  codedErr.Code,
		})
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
