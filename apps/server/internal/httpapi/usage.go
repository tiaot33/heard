package httpapi

import (
	"bytes"
	json "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"

	"github.com/tiaot33/heard/apps/server/internal/service"
)

const maxUsageSettingsBodyBytes = 128 << 10

func (h *Handler) handleGetOpsUsage(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	report, err := h.appSvc.GetOpsUsage(r.Context(), q.Get("range"))
	if err != nil {
		h.writeServiceError(w, "get ops usage", err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (h *Handler) handleGetUsagePricing(w http.ResponseWriter, r *http.Request) {
	view, err := h.appSvc.GetUsagePricing(r.Context())
	if err != nil {
		h.writeServiceError(w, "get usage pricing", err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *Handler) handlePutUsagePricing(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxUsageSettingsBodyBytes)
	if !ok {
		return
	}
	var req service.UpdateUsagePricingRequest
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid usage pricing payload: "+err.Error())
		return
	}
	view, err := h.appSvc.UpdateUsagePricing(r.Context(), req)
	if err != nil {
		h.writeServiceError(w, "update usage pricing", err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *Handler) handleGetUsageBudget(w http.ResponseWriter, r *http.Request) {
	st, err := h.appSvc.GetUsageBudgetStatus(r.Context())
	if err != nil {
		h.writeServiceError(w, "get usage budget", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handlePutUsageBudget(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxUsageSettingsBodyBytes)
	if !ok {
		return
	}
	var req service.UpdateUsageBudgetRequest
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid usage budget payload: "+err.Error())
		return
	}
	st, err := h.appSvc.UpdateUsageBudget(r.Context(), req)
	if err != nil {
		h.writeServiceError(w, "update usage budget", err)
		return
	}
	if (!st.Tripped || st.WokenJobs > 0) && h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleResumeUsageBudget(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	st, err := h.appSvc.ResumeUsageBudgetToday(r.Context())
	if err != nil {
		h.writeServiceError(w, "resume usage budget", err)
		return
	}
	if h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleRecalculateUsageCosts(w http.ResponseWriter, r *http.Request) {
	var req service.RecalculateUsageRequest
	if !readOptionalJSONObjectBody(w, r, maxUsageSettingsBodyBytes, &req) {
		return
	}
	res, err := h.appSvc.RecalculateUsageCosts(r.Context(), req.Scope)
	if err != nil {
		h.writeServiceError(w, "recalculate usage costs", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) handleSyncUsagePricing(w http.ResponseWriter, r *http.Request) {
	var req service.SyncUsagePricingRequest
	if !readOptionalJSONObjectBody(w, r, maxUsageSettingsBodyBytes, &req) {
		return
	}
	res, err := h.appSvc.SyncModelsDevPricing(r.Context(), req.RecalculateUnpriced)
	if err != nil {
		h.writeServiceError(w, "sync models.dev pricing", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func readOptionalJSONObjectBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	if r.Body == nil {
		return true
	}
	if r.ContentLength > maxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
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
		writeError(w, http.StatusBadRequest, "request body must be a JSON object")
		return false
	}
	if err := json.Unmarshal(trimmed, dst, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON payload: "+err.Error())
		return false
	}
	return true
}
