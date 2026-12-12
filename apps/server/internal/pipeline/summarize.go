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

const minSpeakerHintConfidence = 0.5

type SummaryOutput struct {
	Summary            string
	KeyConclusionsJSON string
	ActionItemsJSON    string
	TagsJSON           string
	NewTags            []string
	Drafts             []db.EditDraft
}

func BuildSummarizeRequest(sess db.Session, segments []db.TranscriptSegment, speakers []stats.SpeakerStats) provider.SummarizeRequest {
	var existingTags []string
	if sess.TagsJSON != "" {
		_ = json.Unmarshal([]byte(sess.TagsJSON), &existingTags)
	}

	speakerLabels := make([]string, len(speakers))
	for i, sp := range speakers {
		speakerLabels[i] = sp.SpeakerLabel
	}

	lines := make([]provider.TranscriptLine, len(segments))
	for i, seg := range segments {
		lines[i] = provider.TranscriptLine{
			Speaker: seg.SpeakerLabel,
			StartMs: seg.StartMs,
			EndMs:   seg.EndMs,
			Text:    seg.Text,
		}
	}

	return provider.SummarizeRequest{
		ExistingTitle: sess.Title,
		SourceType:    sess.SourceType,
		SourceApp:     sess.SourceApp,
		DurationMs:    sess.DurationMs,
		ExistingTags:  existingTags,
		Speakers:      speakerLabels,
		Lines:         lines,
	}
}

func BuildSummaryOutput(sess db.Session, speakers []stats.SpeakerStats, res provider.SummarizeResult, nowStr string) (SummaryOutput, error) {
	conclusions := res.KeyConclusions
	if conclusions == nil {
		conclusions = []string{}
	}
	conclusionsBytes, err := json.Marshal(conclusions)
	if err != nil {
		return SummaryOutput{}, fmt.Errorf("marshal key conclusions: %w", err)
	}

	actionItems := res.ActionItems
	if actionItems == nil {
		actionItems = []provider.ActionItem{}
	}
	actionBytes, err := json.Marshal(actionItems)
	if err != nil {
		return SummaryOutput{}, fmt.Errorf("marshal action items: %w", err)
	}

	mergedTagsJSON := mergeSessionTagsJSON(sess.TagsJSON, res.Tags)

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
			SpeakerLabel string `json:"speaker_label"`
			DisplayName  string `json:"display_name"`
		}{
			SpeakerLabel: label,
			DisplayName:  name,
		})
		if err != nil {
			return SummaryOutput{}, fmt.Errorf("marshal rename_speaker draft payload: %w", err)
		}
		drafts = append(drafts, db.EditDraft{
			ID:          uuid.NewV7().String(),
			SessionID:   sess.ID,
			EditType:    "rename_speaker",
			PayloadJSON: string(payloadBytes),
			DiffPreview: fmt.Sprintf("%s -> %s", label, name),
			Reason:      cmp.Or(strings.TrimSpace(h.Reason), "LLM contextual speaker name inference"),
			Status:      "pending_review",
			Source:      "pipeline",
			CreatedAt:   nowStr,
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
		drafts = append(drafts, db.EditDraft{
			ID:          uuid.NewV7().String(),
			SessionID:   sess.ID,
			EditType:    "update_title",
			PayloadJSON: string(payloadBytes),
			DiffPreview: fmt.Sprintf("%s -> %s", oldTitle, titleSug),
			Reason:      "LLM suggested title from meeting transcript",
			Status:      "pending_review",
			Source:      "pipeline",
			CreatedAt:   nowStr,
		})
	}

	return SummaryOutput{
		Summary:            strings.TrimSpace(res.Summary),
		KeyConclusionsJSON: string(conclusionsBytes),
		ActionItemsJSON:    string(actionBytes),
		TagsJSON:           mergedTagsJSON,
		NewTags:            slices.Clone(res.Tags),
		Drafts:             drafts,
	}, nil
}

func mergeSessionTagsJSON(existingJSON string, incoming []string) string {
	var merged []string
	if strings.TrimSpace(existingJSON) != "" {
		_ = json.Unmarshal([]byte(existingJSON), &merged)
	}
	for _, tag := range incoming {
		trimmed := strings.TrimSpace(tag)
		if trimmed != "" && !slices.Contains(merged, trimmed) {
			merged = append(merged, trimmed)
		}
	}
	if len(merged) == 0 {
		return "[]"
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return "[]"
	}
	return string(b)
}
