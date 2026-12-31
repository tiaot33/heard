package httpapi

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"net/http"
	"strconv"
	"strings"

	"github.com/tiaot33/heard/apps/server/internal/service"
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

func (h *Handler) handleRestoreSessionRawTranscript(w http.ResponseWriter, r *http.Request) {
	if !validateEmptyActionBody(w, r) {
		return
	}
	sessionID := r.PathValue("session_id")
	out, err := h.appSvc.RestoreSessionRawTranscript(r.Context(), sessionID)
	if err != nil {
		h.writeServiceError(w, "restore session raw transcript", err)
		return
	}
	if len(out.CancelledLeases) > 0 && h.jobsCancelFn != nil {
		h.jobsCancelFn(out.CancelledLeases...)
	}
	if out.VoiceprintEnqueued && h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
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
		CorrectedText             jsontext.Value `json:"corrected_text"`
		SpeakerLabel              jsontext.Value `json:"speaker_label"`
		ExpectedTranscriptVersion jsontext.Value `json:"expected_transcript_version"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid transcript edit body")
		return
	}
	if len(payload.CorrectedText) == 0 && len(payload.SpeakerLabel) == 0 {
		writeError(w, http.StatusBadRequest, "at least one of corrected_text or speaker_label is required")
		return
	}

	var in service.EditTranscriptSegmentInput
	if len(payload.CorrectedText) > 0 {
		if payload.CorrectedText.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "corrected_text must be a string")
			return
		}
		var correctedText string
		if err := json.Unmarshal(payload.CorrectedText, &correctedText); err != nil {
			writeError(w, http.StatusBadRequest, "invalid corrected_text")
			return
		}
		in.CorrectedText = &correctedText
	}
	if len(payload.SpeakerLabel) > 0 {
		if payload.SpeakerLabel.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "speaker_label must be a string")
			return
		}
		var speakerLabel string
		if err := json.Unmarshal(payload.SpeakerLabel, &speakerLabel); err != nil {
			writeError(w, http.StatusBadRequest, "invalid speaker_label")
			return
		}
		in.SpeakerLabel = &speakerLabel
	}
	if len(payload.ExpectedTranscriptVersion) > 0 {
		if payload.ExpectedTranscriptVersion.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "expected_transcript_version must be a string")
			return
		}
		if err := json.Unmarshal(payload.ExpectedTranscriptVersion, &in.ExpectedTranscriptVersion); err != nil {
			writeError(w, http.StatusBadRequest, "invalid expected_transcript_version")
			return
		}
	}

	out, err := h.appSvc.EditTranscriptSegmentWithInput(r.Context(), sessionID, seq, in)
	if err != nil {
		h.writeServiceError(w, "edit transcript segment", err)
		return
	}
	if len(out.CancelledLeases) > 0 && h.jobsCancelFn != nil {
		h.jobsCancelFn(out.CancelledLeases...)
	}
	if out.VoiceprintEnqueued && h.jobsWakeFn != nil {
		h.jobsWakeFn()
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleSplitTranscriptSegment(w http.ResponseWriter, r *http.Request) {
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
		Parts                     jsontext.Value `json:"parts"`
		SplitAnchor               jsontext.Value `json:"split_anchor"`
		ExpectedTranscriptVersion jsontext.Value `json:"expected_transcript_version"`
	}
	if err := json.Unmarshal(raw, &payload, json.RejectUnknownMembers(true)); err != nil {
		writeError(w, http.StatusBadRequest, "invalid transcript split body")
		return
	}
	if len(payload.Parts) == 0 || payload.Parts.Kind() != '[' {
		writeError(w, http.StatusBadRequest, "parts must be an array of 2 split segments")
		return
	}
	var rawParts []jsontext.Value
	if err := json.Unmarshal(payload.Parts, &rawParts); err != nil {
		writeError(w, http.StatusBadRequest, "invalid parts array")
		return
	}
	if len(rawParts) != 2 {
		writeError(w, http.StatusBadRequest, "parts must contain exactly 2 items")
		return
	}

	parts := make([]service.SplitTranscriptPartInput, 2)
	for i, rp := range rawParts {
		if rp.Kind() != '{' {
			writeError(w, http.StatusBadRequest, "each split part must be an object")
			return
		}
		var partObj struct {
			Text         jsontext.Value `json:"text"`
			SpeakerLabel jsontext.Value `json:"speaker_label"`
		}
		if err := json.Unmarshal(rp, &partObj, json.RejectUnknownMembers(true)); err != nil {
			writeError(w, http.StatusBadRequest, "invalid split part object")
			return
		}
		if len(partObj.Text) == 0 || partObj.Text.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "each split part text must be a string")
			return
		}
		if len(partObj.SpeakerLabel) == 0 || partObj.SpeakerLabel.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "each split part speaker_label must be a string")
			return
		}
		if err := json.Unmarshal(partObj.Text, &parts[i].Text); err != nil {
			writeError(w, http.StatusBadRequest, "invalid split part text")
			return
		}
		if err := json.Unmarshal(partObj.SpeakerLabel, &parts[i].SpeakerLabel); err != nil {
			writeError(w, http.StatusBadRequest, "invalid split part speaker_label")
			return
		}
	}

	var splitAnchor string
	if len(payload.SplitAnchor) > 0 {
		if payload.SplitAnchor.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "split_anchor must be a string")
			return
		}
		if err := json.Unmarshal(payload.SplitAnchor, &splitAnchor); err != nil {
			writeError(w, http.StatusBadRequest, "invalid split_anchor")
			return
		}
	}

	var expectedVersion string
	if len(payload.ExpectedTranscriptVersion) > 0 {
		if payload.ExpectedTranscriptVersion.Kind() != '"' {
			writeError(w, http.StatusBadRequest, "expected_transcript_version must be a string")
			return
		}
		if err := json.Unmarshal(payload.ExpectedTranscriptVersion, &expectedVersion); err != nil {
			writeError(w, http.StatusBadRequest, "invalid expected_transcript_version")
			return
		}
	}

	out, err := h.appSvc.SplitTranscriptSegment(r.Context(), sessionID, seq, service.SplitTranscriptSegmentInput{
		Parts:                     parts,
		SplitAnchor:               splitAnchor,
		ExpectedTranscriptVersion: expectedVersion,
	})
	if err != nil {
		h.writeServiceError(w, "split transcript segment", err)
		return
	}
	if len(out.CancelledLeases) > 0 && h.jobsCancelFn != nil {
		h.jobsCancelFn(out.CancelledLeases...)
	}
	if out.VoiceprintEnqueued && h.jobsWakeFn != nil {
		h.jobsWakeFn()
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
