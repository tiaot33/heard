package httpapi

import (
	json "encoding/json/v2"
	"net/http"
	"net/url"

	"github.com/tiaot33/heard/apps/server/internal/service"
)

const maxDigestGenerateBodyBytes = 16 << 10

func (h *Handler) handleGetDigest(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid query string")
		return
	}
	resp, err := h.appSvc.GetDigest(r.Context(), q.Get("period"), q.Get("date"))
	if err != nil {
		h.writeServiceError(w, "get digest", err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) handleGenerateDigest(w http.ResponseWriter, r *http.Request) {
	raw, ok := readJSONObjectBody(w, r, maxDigestGenerateBodyBytes)
	if !ok {
		return
	}
	var req service.GenerateDigestInput
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid digest generate payload: "+err.Error())
		return
	}
	resp, err := h.appSvc.GenerateDigest(r.Context(), req)
	if err != nil {
		h.writeServiceError(w, "generate digest", err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
