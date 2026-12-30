package httpapi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	DefaultLocalInferUnloadTimeout = 5 * time.Second
	maxLocalInferUnloadRespBytes   = 32 << 10
	maxLocalInferPauseReasonRunes  = 512
)

type LocalInferTarget struct {
	URL        string
	APIKey     string
	Active     bool
	Configured bool
}

type LocalInferOpsManagerConfig struct {
	Store          *db.Store
	AbortInFlight  func(ctx context.Context, now time.Time) (int, error)
	WakeWorker     func()
	ProbeImmediate func(ctx context.Context)
	ResolveTarget  func() LocalInferTarget
	HTTPClient     *http.Client
	Now            func() time.Time
}

type LocalInferOpsManager struct {
	store          *db.Store
	abortInFlight  func(ctx context.Context, now time.Time) (int, error)
	wakeWorker     func()
	probeImmediate func(ctx context.Context)
	resolveTarget  func() LocalInferTarget
	httpClient     *http.Client
	now            func() time.Time

	opMu       sync.Mutex
	mu         sync.RWMutex
	pauseState db.RuntimeLocalInferPauseState
	paused     atomic.Bool
}

func NewLocalInferOpsManager(cfg LocalInferOpsManagerConfig) (*LocalInferOpsManager, error) {
	if cfg.Store == nil {
		return nil, errors.New("local_infer ops store is required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &LocalInferOpsManager{
		store:          cfg.Store,
		abortInFlight:  cfg.AbortInFlight,
		wakeWorker:     cfg.WakeWorker,
		probeImmediate: cfg.ProbeImmediate,
		resolveTarget:  cfg.ResolveTarget,
		httpClient:     cfg.HTTPClient,
		now:            nowFn,
	}, nil
}

func (m *LocalInferOpsManager) SetAbortInFlight(fn func(ctx context.Context, now time.Time) (int, error)) {
	if m == nil {
		return
	}
	m.opMu.Lock()
	m.abortInFlight = fn
	m.opMu.Unlock()
}

func (m *LocalInferOpsManager) SetWakeWorker(fn func()) {
	if m == nil {
		return
	}
	m.opMu.Lock()
	m.wakeWorker = fn
	m.opMu.Unlock()
}

func (m *LocalInferOpsManager) SetProbeImmediate(fn func(ctx context.Context)) {
	if m == nil {
		return
	}
	m.opMu.Lock()
	m.probeImmediate = fn
	m.opMu.Unlock()
}

func (m *LocalInferOpsManager) SetResolveTarget(fn func() LocalInferTarget) {
	if m == nil {
		return
	}
	m.opMu.Lock()
	m.resolveTarget = fn
	m.opMu.Unlock()
}

// LoadInitial loads persisted local_infer_paused state from SQLite runtime_settings.
func (m *LocalInferOpsManager) LoadInitial(ctx context.Context) (db.RuntimeLocalInferPauseState, error) {
	if m == nil || m.store == nil {
		return db.RuntimeLocalInferPauseState{}, nil
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	saved, ok, err := m.store.GetRuntimeLocalInferPauseState(ctx)
	if err != nil {
		return db.RuntimeLocalInferPauseState{}, err
	}
	if !ok || !saved.Paused {
		saved = db.RuntimeLocalInferPauseState{}
	}
	m.mu.Lock()
	m.pauseState = saved
	m.paused.Store(saved.Paused)
	m.mu.Unlock()
	return saved, nil
}

func (m *LocalInferOpsManager) IsPaused() bool {
	if m == nil {
		return false
	}
	return m.paused.Load()
}

func (m *LocalInferOpsManager) PauseState() db.RuntimeLocalInferPauseState {
	if m == nil {
		return db.RuntimeLocalInferPauseState{}
	}
	m.mu.RLock()
	st := m.pauseState
	m.mu.RUnlock()
	return st
}

// ApplyLocalInferPauseState populates paused/paused_at/pause_reason on node cleanly.
func ApplyLocalInferPauseState(node *LocalInferNodeStatus, st db.RuntimeLocalInferPauseState) {
	if node == nil {
		return
	}
	node.Paused = st.Paused
	if st.Paused {
		node.PausedAt = st.PausedAt
		node.PauseReason = st.Reason
	} else {
		node.PausedAt = ""
		node.PauseReason = ""
	}
}

func normalizeLocalInferPauseReason(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Join(strings.Fields(b.String()), " ")
	runes := []rune(cleaned)
	if len(runes) > maxLocalInferPauseReasonRunes {
		return string(runes[:maxLocalInferPauseReasonRunes])
	}
	return cleaned
}

func (m *LocalInferOpsManager) Pause(ctx context.Context, abortInFlight bool, reason string, reasonProvided bool) (db.RuntimeLocalInferPauseState, int, error) {
	if m == nil || m.store == nil {
		return db.RuntimeLocalInferPauseState{}, 0, errors.New("local_infer ops manager is not configured")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	cur := m.PauseState()
	now := m.now().UTC()
	pausedAt := now.Format(time.RFC3339)
	if cur.Paused && strings.TrimSpace(cur.PausedAt) != "" {
		pausedAt = strings.TrimSpace(cur.PausedAt)
	}
	effReason := cur.Reason
	if !cur.Paused {
		effReason = ""
	}
	if reasonProvided {
		effReason = normalizeLocalInferPauseReason(reason)
	}

	next := db.RuntimeLocalInferPauseState{
		Paused:   true,
		PausedAt: pausedAt,
		Reason:   effReason,
	}
	if err := m.store.SaveRuntimeLocalInferPauseState(ctx, next, now); err != nil {
		return db.RuntimeLocalInferPauseState{}, 0, err
	}

	m.mu.Lock()
	m.pauseState = next
	m.paused.Store(true)
	m.mu.Unlock()

	var aborted int
	if abortInFlight && m.abortInFlight != nil {
		n, err := m.abortInFlight(ctx, now)
		if err != nil {
			return next, n, err
		}
		aborted = n
	}
	return next, aborted, nil
}

func (m *LocalInferOpsManager) Resume(ctx context.Context) (int, error) {
	if m == nil || m.store == nil {
		return 0, errors.New("local_infer ops manager is not configured")
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()

	wasPaused := m.IsPaused()
	now := m.now().UTC()
	next := db.RuntimeLocalInferPauseState{Paused: false}
	if err := m.store.SaveRuntimeLocalInferPauseState(ctx, next, now); err != nil {
		return 0, err
	}

	m.mu.Lock()
	m.pauseState = next
	m.paused.Store(false)
	m.mu.Unlock()

	woken, err := m.store.WakeLocalInferJobsOnResume(ctx, wasPaused, now)
	if m.wakeWorker != nil {
		m.wakeWorker()
	}
	if err != nil {
		return 0, err
	}
	return woken, nil
}

func (m *LocalInferOpsManager) Unload(ctx context.Context, fallbackTarget func() LocalInferTarget) (unloaded bool, httpStatus int, errMsg string) {
	if m == nil {
		return false, http.StatusBadRequest, "local_infer is not configured or active"
	}
	var target LocalInferTarget
	m.opMu.Lock()
	resolver := m.resolveTarget
	probeImmediate := m.probeImmediate
	customClient := m.httpClient
	m.opMu.Unlock()

	if resolver != nil {
		target = resolver()
	} else if fallbackTarget != nil {
		target = fallbackTarget()
	}

	if (!target.Active && !target.Configured) || strings.TrimSpace(target.URL) == "" {
		return false, http.StatusBadRequest, "local_infer is not configured or active"
	}
	baseURL := config.NormalizeLocalInferRootURL(target.URL)
	if baseURL == "" {
		return false, http.StatusBadRequest, "local_infer URL is empty"
	}
	if err := validateSettingsHTTPURL("local_infer.url", baseURL); err != nil {
		return false, http.StatusBadRequest, err.Error()
	}

	apiKey := strings.TrimSpace(target.APIKey)
	unloadCtx, cancel := context.WithTimeout(ctx, DefaultLocalInferUnloadTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(unloadCtx, http.MethodPost, baseURL+"/v1/runtime/unload", strings.NewReader("{}"))
	if err != nil {
		return false, http.StatusBadRequest, "invalid local_infer URL"
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	client := noRedirectProbeClient(customClient, DefaultLocalInferUnloadTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return false, http.StatusBadGateway, fmt.Sprintf("failed to reach local_infer node: %s", redactProbeSecret(err.Error(), apiKey))
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxLocalInferUnloadRespBytes))
	_ = resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		if readErr != nil {
			return false, http.StatusBadGateway, "failed reading local_infer unload response"
		}
		var out struct {
			Status   string `json:"status"`
			Unloaded bool   `json:"unloaded"`
		}
		if err := json.Unmarshal(raw, &out); err != nil || !strings.EqualFold(strings.TrimSpace(out.Status), "ok") {
			return false, http.StatusBadGateway, "invalid response from local_infer unload endpoint"
		}
		if probeImmediate != nil {
			probeImmediate(ctx)
		}
		return out.Unloaded, http.StatusOK, ""

	case resp.StatusCode == http.StatusConflict:
		return false, http.StatusConflict, "cannot unload while an inference job is active"

	case resp.StatusCode >= 300 && resp.StatusCode <= 399:
		return false, http.StatusBadGateway, fmt.Sprintf("unexpected HTTP %d redirect from local_infer node", resp.StatusCode)

	default:
		detail := extractSanitizedUpstreamError(raw, apiKey)
		if detail != "" {
			return false, http.StatusBadGateway, fmt.Sprintf("local_infer unload returned HTTP %d: %s", resp.StatusCode, detail)
		}
		return false, http.StatusBadGateway, fmt.Sprintf("local_infer unload returned HTTP %d", resp.StatusCode)
	}
}

func extractSanitizedUpstreamError(raw []byte, secrets ...string) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return ""
	}
	var envelope struct {
		Error jsontext.Value `json:"error"`
	}
	if json.Unmarshal(trimmed, &envelope) == nil && len(envelope.Error) > 0 {
		if envelope.Error.Kind() == '"' {
			var s string
			if json.Unmarshal(envelope.Error, &s) == nil && strings.TrimSpace(s) != "" {
				return redactProbeSecret(s, secrets...)
			}
		} else if envelope.Error.Kind() == '{' {
			var obj struct {
				Message string `json:"message"`
			}
			if json.Unmarshal(envelope.Error, &obj) == nil && strings.TrimSpace(obj.Message) != "" {
				return redactProbeSecret(obj.Message, secrets...)
			}
		}
	}
	return redactProbeSecret(string(trimmed), secrets...)
}

type LocalInferPauseResponse struct {
	Status      string                `json:"status"`
	Paused      bool                  `json:"paused"`
	PausedAt    string                `json:"paused_at"`
	Reason      string                `json:"reason"`
	AbortedJobs int                   `json:"aborted_jobs"`
	LocalInfer  *LocalInferNodeStatus `json:"local_infer"`
}

type LocalInferResumeResponse struct {
	Status     string                `json:"status"`
	Paused     bool                  `json:"paused"`
	WokenJobs  int                   `json:"woken_jobs"`
	LocalInfer *LocalInferNodeStatus `json:"local_infer"`
}

type LocalInferUnloadResponse struct {
	Status   string `json:"status"`
	Unloaded bool   `json:"unloaded"`
}

func decodeLocalInferPauseBody(w http.ResponseWriter, r *http.Request) (abortInFlight bool, reason string, reasonProvided bool, ok bool) {
	abortInFlight = true
	if r.Body == nil {
		return true, "", false, true
	}
	if r.ContentLength > maxDraftActionBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return false, "", false, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDraftActionBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		if _, isMax := errors.AsType[*http.MaxBytesError](err); isMax {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return false, "", false, false
		}
		writeError(w, http.StatusBadRequest, "failed reading request body")
		return false, "", false, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true, "", false, true
	}
	if trimmed[0] != '{' {
		writeError(w, http.StatusBadRequest, "request body must be empty or a JSON object")
		return false, "", false, false
	}
	var payload struct {
		AbortInFlight jsontext.Value `json:"abort_in_flight"`
		Reason        jsontext.Value `json:"reason"`
	}
	if err := json.Unmarshal(trimmed, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid local-infer pause request body")
		return false, "", false, false
	}
	if len(payload.AbortInFlight) > 0 && string(bytes.TrimSpace(payload.AbortInFlight)) != "null" {
		if payload.AbortInFlight.Kind() != 't' && payload.AbortInFlight.Kind() != 'f' {
			writeError(w, http.StatusBadRequest, "abort_in_flight must be a boolean")
			return false, "", false, false
		}
		if err := json.Unmarshal(payload.AbortInFlight, &abortInFlight); err != nil {
			writeError(w, http.StatusBadRequest, "invalid abort_in_flight")
			return false, "", false, false
		}
	}
	if len(payload.Reason) > 0 && string(bytes.TrimSpace(payload.Reason)) != "null" {
		if payload.Reason.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "reason must be a string")
			return false, "", false, false
		}
		if err := json.Unmarshal(payload.Reason, &reason); err != nil {
			writeError(w, http.StatusBadRequest, "invalid reason")
			return false, "", false, false
		}
		reasonProvided = true
	}
	return abortInFlight, reason, reasonProvided, true
}

func (h *Handler) currentOpsNodeStatus() *LocalInferNodeStatus {
	caps := h.currentCapabilities()
	if caps.LocalInfer != nil {
		return caps.LocalInfer
	}
	node := &LocalInferNodeStatus{
		Active: caps.LocalInferActive,
		Online: caps.LocalInferOnline,
	}
	if h.localInferOps != nil {
		ApplyLocalInferPauseState(node, h.localInferOps.PauseState())
	}
	return node
}

func (h *Handler) resolveDefaultLocalInferTarget() LocalInferTarget {
	if h.pipelineSettings != nil {
		eff := h.pipelineSettings.EffectiveConfig()
		snap := h.pipelineSettings.Snapshot()
		configured := eff.LocalInferConfigured() || eff.EffectiveASRProvider() == "local_infer"
		var (
			nodeActive bool
			nodeURL    string
		)
		if snap.LocalInfer.Node != nil {
			nodeActive = snap.LocalInfer.Node.Active
			nodeURL = strings.TrimSpace(snap.LocalInfer.Node.URL)
		}
		active := nodeActive || configured
		targetURL := nodeURL
		if targetURL == "" && configured {
			targetURL = cmp.Or(eff.NormalizedLocalInferURL(), config.DefaultLocalInferLoopbackURL)
		}
		return LocalInferTarget{
			URL:        targetURL,
			APIKey:     strings.TrimSpace(eff.LocalInferAPIKey),
			Active:     active,
			Configured: configured,
		}
	}
	caps := h.currentCapabilities()
	if caps.LocalInfer != nil {
		return LocalInferTarget{
			URL:        strings.TrimSpace(caps.LocalInfer.URL),
			Active:     caps.LocalInfer.Active || caps.LocalInferActive,
			Configured: caps.LocalInfer.Configured,
		}
	}
	return LocalInferTarget{}
}

func (h *Handler) handlePauseLocalInfer(w http.ResponseWriter, r *http.Request) {
	if h.localInferOps == nil {
		writeError(w, http.StatusNotFound, "local_infer ops API is not enabled")
		return
	}
	abortInFlight, reason, reasonProvided, ok := decodeLocalInferPauseBody(w, r)
	if !ok {
		return
	}
	st, aborted, err := h.localInferOps.Pause(r.Context(), abortInFlight, reason, reasonProvided)
	if err != nil {
		h.logger.Error("pause local_infer failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	node := h.currentOpsNodeStatus()
	ApplyLocalInferPauseState(node, st)
	writeJSON(w, http.StatusOK, LocalInferPauseResponse{
		Status:      "ok",
		Paused:      true,
		PausedAt:    st.PausedAt,
		Reason:      st.Reason,
		AbortedJobs: aborted,
		LocalInfer:  node,
	})
}

func (h *Handler) handleResumeLocalInfer(w http.ResponseWriter, r *http.Request) {
	if h.localInferOps == nil {
		writeError(w, http.StatusNotFound, "local_infer ops API is not enabled")
		return
	}
	if !validateEmptyActionBody(w, r) {
		return
	}
	woken, err := h.localInferOps.Resume(r.Context())
	if err != nil {
		h.logger.Error("resume local_infer failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal server error")
		return
	}
	node := h.currentOpsNodeStatus()
	ApplyLocalInferPauseState(node, db.RuntimeLocalInferPauseState{Paused: false})
	writeJSON(w, http.StatusOK, LocalInferResumeResponse{
		Status:     "ok",
		Paused:     false,
		WokenJobs:  woken,
		LocalInfer: node,
	})
}

func (h *Handler) handleUnloadLocalInfer(w http.ResponseWriter, r *http.Request) {
	if h.localInferOps == nil {
		writeError(w, http.StatusNotFound, "local_infer ops API is not enabled")
		return
	}
	if !validateEmptyActionBody(w, r) {
		return
	}
	unloaded, status, errMsg := h.localInferOps.Unload(r.Context(), h.resolveDefaultLocalInferTarget)
	if status != http.StatusOK {
		writeError(w, status, errMsg)
		return
	}
	writeJSON(w, http.StatusOK, LocalInferUnloadResponse{
		Status:   "ok",
		Unloaded: unloaded,
	})
}
