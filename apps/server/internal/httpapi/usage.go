package httpapi

import (
	json "encoding/json/v2"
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
