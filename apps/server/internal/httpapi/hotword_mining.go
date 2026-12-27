package httpapi

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"strconv"
	"strings"
)

func (h *Handler) handleAcceptHotwordSuggestion(w http.ResponseWriter, r *http.Request) {
	term, ok := decodeSingleTermBody(w, r, "invalid accept suggestion body")
	if !ok {
		return
	}
	out, err := h.appSvc.AcceptHotwordSuggestion(r.Context(), term)
	if err != nil {
		h.writeServiceError(w, "accept hotword suggestion", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleIgnoreHotwordSuggestion(w http.ResponseWriter, r *http.Request) {
	term, ok := decodeSingleTermBody(w, r, "invalid ignore suggestion body")
	if !ok {
		return
	}
	if err := h.appSvc.IgnoreHotwordSuggestion(r.Context(), term); err != nil {
		h.writeServiceError(w, "ignore hotword suggestion", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ignored":   true,
		"dismissed": true,
		"term":      strings.TrimSpace(term),
	})
}

func (h *Handler) handleEditTranscriptSegment(w http.ResponseWriter, r *http.Request) {
	sessionID := r.PathValue("session_id")
	rawSeq := strings.TrimSpace(r.PathValue("seq"))
	seq, err := strconv.Atoi(rawSeq)
	if err != nil || seq < 0 {
		writeError(w, http.StatusBadRequest, "seq must be a non-negative integer")
		return
	}
	raw, ok := readJSONObjectBody(w, r, maxSessionUpdateBodyBytes)
	if !ok {
		return
	}
	var payload struct {
		CorrectedText jsontext.Value `json:"corrected_text"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid transcript edit body")
		return
	}
	if len(payload.CorrectedText) == 0 || payload.CorrectedText.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "corrected_text must be a string")
		return
	}
	var correctedText string
	if err := json.Unmarshal(payload.CorrectedText, &correctedText); err != nil {
		writeError(w, http.StatusBadRequest, "invalid corrected_text")
		return
	}
	out, err := h.appSvc.EditTranscriptSegment(r.Context(), sessionID, seq, correctedText)
	if err != nil {
		h.writeServiceError(w, "edit transcript segment", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func decodeSingleTermBody(w http.ResponseWriter, r *http.Request, invalidMsg string) (string, bool) {
	raw, ok := readJSONObjectBody(w, r, maxDraftActionBodyBytes)
	if !ok {
		return "", false
	}
	var payload struct {
		Term jsontext.Value `json:"term"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, invalidMsg)
		return "", false
	}
	if len(payload.Term) == 0 || payload.Term.Kind() != '"' {
		writeError(w, http.StatusBadRequest, "term must be a string")
		return "", false
	}
	var term string
	if err := json.Unmarshal(payload.Term, &term); err != nil {
		writeError(w, http.StatusBadRequest, "invalid term")
		return "", false
	}
	return term, true
}
