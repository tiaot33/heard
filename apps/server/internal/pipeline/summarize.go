package pipeline

import (
	"cmp"
	json "encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

const (
	minSpeakerHintConfidence   = 0.5
	shortEpisodePreviewMaxRunes = 160
)

type SummaryOutput struct {
	Kind               string
	Summary            string
	KeyConclusionsJSON string
	NewTags            []string
	Drafts             []db.EditDraft
}

func BuildSummarizeRequest(sess db.Session, segments []db.TranscriptSegment, speakers []stats.SpeakerStats) provider.SummarizeRequest {
	return BuildSummarizeRequestWithContext(sess, segments, speakers, nil, nil)
}

func BuildSummarizeRequestWithContext(
	sess db.Session,
	segments []db.TranscriptSegment,
	speakers []stats.SpeakerStats,
	displayNames map[string]string,
	knownContacts []string,
) provider.SummarizeRequest {
	var existingTags []string
	if sess.TagsJSON != "" {
		_ = json.Unmarshal([]byte(sess.TagsJSON), &existingTags)
	}

	speakerLabels := make([]string, 0, len(speakers)+len(knownContacts))
	usedDisplayNames := make(map[string]bool, len(displayNames))
	for _, sp := range speakers {
		if dn := strings.TrimSpace(displayNames[sp.SpeakerLabel]); dn != "" && dn != sp.SpeakerLabel {
			speakerLabels = append(speakerLabels, fmt.Sprintf("%s (%s)", sp.SpeakerLabel, dn))
			usedDisplayNames[dn] = true
		} else {
			speakerLabels = append(speakerLabels, sp.SpeakerLabel)
		}
	}
	for _, contact := range knownContacts {
		c := strings.TrimSpace(contact)
		if c == "" || usedDisplayNames[c] {
			continue
		}
		speakerLabels = append(speakerLabels, "contact:"+c)
		usedDisplayNames[c] = true
	}

	lines := make([]provider.TranscriptLine, len(segments))
	for i, seg := range segments {
		spk := seg.SpeakerLabel
		if dn := strings.TrimSpace(displayNames[seg.SpeakerLabel]); dn != "" {
			spk = dn
		}
		lines[i] = provider.TranscriptLine{
			Speaker: spk,
			StartMs: seg.StartMs,
			EndMs:   seg.EndMs,
			Text:    seg.EffectiveText(),
		}
	}

	return provider.SummarizeRequest{
		ExistingTitle: sess.Title,
		SourceType:    sess.SourceType,
		SourceApp:     sess.SourceApp,
		StartedAt:     sess.StartedAt,
		DurationMs:    sess.DurationMs,
		ExistingTags:  existingTags,
		Speakers:      speakerLabels,
		Lines:         lines,
	}
}

func BuildLightweightShortSummary(sess db.Session, asset db.AudioAsset, segments []db.TranscriptSegment, speakers []stats.SpeakerStats) SummaryOutput {
	var kind string
	switch {
	case asset.ChannelLayout == "dual_me_remote" || db.IsMeetingSourceApp(sess.SourceApp):
		kind = db.SessionKindMeeting
	case len(speakers) <= 1:
		kind = db.SessionKindVoiceNote
	default:
		kind = db.SessionKindConversation
	}

	parts := make([]string, 0, len(segments))
	multiSpeaker := len(speakers) > 1
	for _, seg := range segments {
		txt := strings.TrimSpace(seg.EffectiveText())
		if txt == "" {
			continue
		}
		if multiSpeaker && strings.TrimSpace(seg.SpeakerLabel) != "" {
			parts = append(parts, seg.SpeakerLabel+": "+txt)
		} else {
			parts = append(parts, txt)
		}
	}
	summary := strings.Join(parts, " ")
	runes := []rune(summary)
	if len(runes) > shortEpisodePreviewMaxRunes {
		summary = string(runes[:shortEpisodePreviewMaxRunes]) + "..."
	}
	return SummaryOutput{
		Kind:               kind,
		Summary:            summary,
		KeyConclusionsJSON: "[]",
	}
}

func BuildSummaryOutput(sess db.Session, speakers []stats.SpeakerStats, res provider.SummarizeResult, nowStr string) (SummaryOutput, error) {
	return BuildSummaryOutputWithContext(sess, speakers, res, false, nowStr)
}

func BuildSummaryOutputWithContext(sess db.Session, speakers []stats.SpeakerStats, res provider.SummarizeResult, hasPreMatchedSelf bool, nowStr string) (SummaryOutput, error) {
	conclusions := res.KeyConclusions
	if conclusions == nil {
		conclusions = []string{}
	}
	conclusionsBytes, err := json.Marshal(conclusions)
	if err != nil {
		return SummaryOutput{}, fmt.Errorf("marshal key conclusions: %w", err)
	}

	knownSpeakers := make(map[string]bool, len(speakers))
	for _, sp := range speakers {
		knownSpeakers[sp.SpeakerLabel] = true
	}

	bestHints := make(map[string]provider.SpeakerHint)
	var hintOrder []string
	for _, h := range res.SpeakerHints {
		label := strings.TrimSpace(h.SpeakerLabel)
		name := strings.TrimSpace(h.DisplayName)
		if label == "" || name == "" || label == stats.SelfSpeakerLabel || label == name {
			continue
		}
		if !knownSpeakers[label] {
			continue
		}
		if h.Confidence < minSpeakerHintConfidence {
			continue
		}
		if prev, exists := bestHints[label]; !exists {
			bestHints[label] = h
			hintOrder = append(hintOrder, label)
		} else if h.Confidence > prev.Confidence {
			bestHints[label] = h
		}
	}

	var drafts []db.EditDraft
	for _, label := range hintOrder {
		h := bestHints[label]
		name := strings.TrimSpace(h.DisplayName)
		payloadBytes, err := json.Marshal(struct {
			SpeakerLabel string  `json:"speaker_label"`
			DisplayName  string  `json:"display_name"`
			Confidence   float64 `json:"confidence,omitzero"`
		}{
			SpeakerLabel: label,
			DisplayName:  name,
			Confidence:   h.Confidence,
		})
		if err != nil {
			return SummaryOutput{}, fmt.Errorf("marshal rename_speaker draft payload: %w", err)
		}
		baseBytes, err := json.Marshal(struct {
			DisplayName string `json:"display_name"`
		}{DisplayName: ""})
		if err != nil {
			return SummaryOutput{}, fmt.Errorf("marshal rename_speaker base snapshot: %w", err)
		}
		drafts = append(drafts, db.EditDraft{
			ID:           uuid.NewV7().String(),
			SessionID:    sess.ID,
			EditType:     "rename_speaker",
			PayloadJSON:  string(payloadBytes),
			DiffPreview:  fmt.Sprintf("%s -> %s", label, name),
			Reason:       cmp.Or(strings.TrimSpace(h.Reason), "LLM contextual speaker name inference"),
			Status:       "pending_review",
			Source:       "pipeline",
			BaseSnapshot: string(baseBytes),
			CreatedAt:    nowStr,
		})
	}

	if titleSug := strings.TrimSpace(res.TitleSuggestion); titleSug != "" && titleSug != strings.TrimSpace(sess.Title) {
		payloadBytes, err := json.Marshal(struct {
			Title string `json:"title"`
		}{Title: titleSug})
		if err != nil {
			return SummaryOutput{}, fmt.Errorf("marshal update_title draft payload: %w", err)
		}
		oldTitle := strings.TrimSpace(sess.Title)
		if oldTitle == "" {
			oldTitle = "(untitled)"
		}
		baseBytes, err := json.Marshal(struct {
			Title string `json:"title"`
		}{Title: sess.Title})
		if err != nil {
			return SummaryOutput{}, fmt.Errorf("marshal update_title base snapshot: %w", err)
		}
		drafts = append(drafts, db.EditDraft{
			ID:           uuid.NewV7().String(),
			SessionID:    sess.ID,
			EditType:     "update_title",
			PayloadJSON:  string(payloadBytes),
			DiffPreview:  fmt.Sprintf("%s -> %s", oldTitle, titleSug),
			Reason:       "LLM suggested title from meeting transcript",
			Status:       "pending_review",
			Source:       "pipeline",
			BaseSnapshot: string(baseBytes),
			CreatedAt:    nowStr,
		})
	}

	effectiveKind := strings.TrimSpace(res.Kind)
	if !db.IsValidSessionKind(effectiveKind) {
		effectiveKind = sess.Kind
	}
	if effectiveKind == db.SessionKindMediaOrNoise && isProtectedFromNoiseKind(sess, speakers, hasPreMatchedSelf) {
		effectiveKind = fallbackNonNoiseKind(sess)
	}
	if !db.IsValidSessionKind(effectiveKind) {
		effectiveKind = db.SessionKindMeeting
	}
	if effectiveKind == db.SessionKindMediaOrNoise {
		drafts = nil
	}

	return SummaryOutput{
		Kind:               effectiveKind,
		Summary:            strings.TrimSpace(res.Summary),
		KeyConclusionsJSON: string(conclusionsBytes),
		NewTags:            slices.Clone(res.Tags),
		Drafts:             drafts,
	}, nil
}

func isProtectedFromNoiseKind(sess db.Session, speakers []stats.SpeakerStats, hasPreMatchedSelf bool) bool {
	if hasPreMatchedSelf {
		return true
	}
	switch sess.SourceType {
	case "desktop_macos", "desktop_windows", "phone_call":
		return true
	}
	if db.IsMeetingSourceApp(sess.SourceApp) {
		return true
	}
	for _, sp := range speakers {
		if sp.SpeakerLabel == stats.SelfSpeakerLabel && (sp.TalkDurationMs > 0 || sp.TurnCount > 0) {
			return true
		}
	}
	return false
}

func fallbackNonNoiseKind(sess db.Session) string {
	if db.IsValidSessionKind(sess.Kind) && sess.Kind != db.SessionKindMediaOrNoise {
		return sess.Kind
	}
	if sess.SourceType == "desktop_macos" || sess.SourceType == "desktop_windows" || db.IsMeetingSourceApp(sess.SourceApp) {
		return db.SessionKindMeeting
	}
	if sess.SourceType == "phone_memo" {
		return db.SessionKindVoiceNote
	}
	return db.SessionKindConversation
}
