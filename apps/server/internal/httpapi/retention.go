package httpapi

import (
	"bytes"
	json "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/tiaot33/heard/apps/server/internal/service"
)

const maxRetentionBodyBytes = 128 << 10

func (h *Handler) handleGetRetentionRules(w http.ResponseWriter, r *http.Request) {
	st, err := h.appSvc.GetRetentionState(r.Context())
	if err != nil {
		h.writeServiceError(w, "get retention rules", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handlePutRetentionRules(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxRetentionBodyBytes)
	if !ok {
		return
	}
	var req service.UpdateRetentionRequest
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid retention update payload: "+err.Error())
		return
	}
	st, err := h.appSvc.UpdateRetention(r.Context(), req)
	if err != nil {
		h.writeServiceError(w, "update retention rules", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handlePutRetentionRuleByID(w http.ResponseWriter, r *http.Request) {
	ruleID := strings.TrimSpace(r.PathValue("rule_id"))
	if ruleID == "" {
		writeError(w, http.StatusBadRequest, "rule_id is required")
		return
	}
	raw, ok := readJSONObjectBody(w, r, maxRetentionBodyBytes)
	if !ok {
		return
	}
	var ruleIn service.RetentionRuleInput
	if err := json.Unmarshal(raw, &ruleIn, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid retention rule payload: "+err.Error())
		return
	}
	if strings.TrimSpace(ruleIn.ID) != "" && strings.TrimSpace(ruleIn.ID) != ruleID {
		writeError(w, http.StatusBadRequest, "rule id in body does not match path rule_id")
		return
	}
	ruleIn.ID = ruleID
	st, err := h.appSvc.UpdateRetention(r.Context(), service.UpdateRetentionRequest{Rule: &ruleIn})
	if err != nil {
		h.writeServiceError(w, "update retention rule", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleDeleteRetentionRule(w http.ResponseWriter, r *http.Request) {
	ruleID := strings.TrimSpace(r.PathValue("rule_id"))
	if ruleID == "" {
		if q, err := url.ParseQuery(r.URL.RawQuery); err == nil {
			ruleID = strings.TrimSpace(q.Get("id"))
		}
	}
	if ruleID == "" && r.Body != nil {
		if r.ContentLength > maxRetentionBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRetentionBodyBytes)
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
			var body struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(trimmed, &body, json.RejectUnknownMembers(true)); err != nil {
				writeError(w, http.StatusBadRequest, "invalid delete retention rule payload: "+err.Error())
				return
			}
			ruleID = strings.TrimSpace(body.ID)
		}
	}
	if ruleID == "" {
		writeError(w, http.StatusBadRequest, "rule_id is required")
		return
	}
	st, err := h.appSvc.DeleteRetentionRule(r.Context(), ruleID)
	if err != nil {
		h.writeServiceError(w, "delete retention rule", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handleRetentionDryRun(w http.ResponseWriter, r *http.Request) {
	var req service.RetentionDryRunRequest
	if r.Body != nil {
		if r.ContentLength > maxRetentionBodyBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds maximum allowed size")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxRetentionBodyBytes)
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
			if err := json.Unmarshal(trimmed, &req, json.RejectUnknownMembers(true)); err != nil {
				writeError(w, http.StatusBadRequest, "invalid retention dry-run payload: "+err.Error())
				return
			}
		}
	}
	out, err := h.appSvc.DryRunRetention(r.Context(), h.archiveDir(), req)
	if err != nil {
		h.writeServiceError(w, "retention dry-run", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleRetentionRun(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	out, err := h.appSvc.RunRetention(r.Context(), h.archiveDir(), "manual")
	if err != nil {
		h.writeServiceError(w, "run retention cleanup", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
