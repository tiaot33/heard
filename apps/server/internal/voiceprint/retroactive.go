package voiceprint

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

type renameDraftBaseSnapshot struct {
	DisplayName string `json:"display_name"`
}

func RunRetroactiveMatchTx(
	ctx context.Context,
	tx *sql.Tx,
	modelID string,
	thresholds MatchThresholds,
	nowStr string,
) (int, error) {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return 0, nil
	}
	if thresholds.HighThreshold <= 0 {
		thresholds = DefaultMatchThresholds()
	}

	verifiedRows, err := db.ListVerifiedEmbeddingsTx(ctx, tx, modelID)
	if err != nil {
		return 0, err
	}
	if len(verifiedRows) == 0 {
		return 0, nil
	}

	gallery := make([]GallerySample, 0, len(verifiedRows))
	for _, row := range verifiedRows {
		vec, decErr := DecodeVectorBlob(row.VectorBlob, row.Dim)
		if decErr != nil {
			continue
		}
		gallery = append(gallery, GallerySample{
			ID:           row.ID,
			SpeakerID:    row.SpeakerID,
			DisplayName:  row.DisplayName,
			IsSelf:       row.IsSelf,
			SourceType:   row.SourceType,
			Vector:       vec,
			SpeechMs:     row.SpeechMs,
			QualityScore: row.QualityScore,
		})
	}
	if len(gallery) == 0 {
		return 0, nil
	}

	var selfSpeakerID string
	_ = tx.QueryRowContext(ctx, `SELECT id FROM speakers WHERE is_self = 1 ORDER BY created_at ASC, id ASC LIMIT 1`).Scan(&selfSpeakerID)

	unmatchedRows, err := db.ListUnmatchedEmbeddingsTx(ctx, tx, modelID)
	if err != nil {
		return 0, err
	}

	created := 0
	for _, u := range unmatchedRows {
		if u.SpeakerLabel == stats.SelfSpeakerLabel {
			continue
		}
		vec, decErr := DecodeVectorBlob(u.VectorBlob, u.Dim)
		if decErr != nil {
			continue
		}

		var (
			curSpeakerID   sql.NullString
			curDisplayName string
			curConfirmedAt string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT speaker_id, display_name, confirmed_at
			FROM session_speakers
			WHERE session_id = ? AND speaker_label = ?
		`, u.SessionID, u.SpeakerLabel).Scan(&curSpeakerID, &curDisplayName, &curConfirmedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return created, fmt.Errorf("check session_speakers for retroactive match: %w", err)
		}
		if curConfirmedAt != "" || (curSpeakerID.Valid && strings.TrimSpace(curSpeakerID.String) != "") {
			continue
		}

		draftState, err := inspectRetroactiveDraftStateTx(ctx, tx, u.SessionID, u.SpeakerLabel, selfSpeakerID)
		if err != nil {
			return created, err
		}
		if draftState.hasExternalPending || draftState.hasVoiceprintPending {
			continue
		}

		decision := EvaluateMatch(vec, u.SourceType, u.SpeechMs, gallery, draftState.llmHint, thresholds)
		if decision.Best == nil || (decision.Action != ActionDraftRename && decision.Action != ActionAutoBindSelf) {
			continue
		}
		if draftState.rejectedNames[strings.TrimSpace(decision.Best.DisplayName)] || (decision.Best.IsSelf && draftState.rejectedSelf) {
			continue
		}

		for _, pid := range draftState.pipelineDraftIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, pid); err != nil {
				return created, fmt.Errorf("replace pipeline draft %s during retroactive match: %w", pid, err)
			}
		}

		source := cmp.Or(decision.Attribution, "voiceprint")
		payload := RenameSpeakerDraftPayload{
			SpeakerLabel:   u.SpeakerLabel,
			DisplayName:    decision.Best.DisplayName,
			SpeakerID:      decision.Best.SpeakerID,
			Confidence:     decision.Best.Score,
			SpeechMs:       u.SpeechMs,
			Attribution:    source,
			Conflict:       decision.Conflict,
			ConflictReason: decision.ConflictReason,
			Candidates:     decision.Candidates,
			SampleStartMs:  u.SampleStartMs,
			SampleEndMs:    u.SampleEndMs,
		}
		if draftState.llmHint != nil {
			payload.LLMHint = strings.TrimSpace(draftState.llmHint.DisplayName)
		}

		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return created, fmt.Errorf("marshal retroactive draft payload: %w", err)
		}
		baseBytes, err := json.Marshal(renameDraftBaseSnapshot{DisplayName: curDisplayName})
		if err != nil {
			return created, fmt.Errorf("marshal retroactive draft base: %w", err)
		}
		fromLabel := cmp.Or(strings.TrimSpace(curDisplayName), u.SpeakerLabel)
		diffPreview := fmt.Sprintf("%s: %s -> %s", u.SpeakerLabel, fromLabel, decision.Best.DisplayName)
		reason := fmt.Sprintf("历史声纹追认匹配「%s」（相似度 %.2f，有效语音 %.1fs）", decision.Best.DisplayName, decision.Best.Score, float64(u.SpeechMs)/1000.0)
		if decision.Conflict && decision.ConflictReason != "" {
			reason = decision.ConflictReason
		} else if decision.Attribution == "hybrid" {
			reason = fmt.Sprintf("历史声纹与 LLM 共同确认「%s」（相似度 %.2f，有效语音 %.1fs）", decision.Best.DisplayName, decision.Best.Score, float64(u.SpeechMs)/1000.0)
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (
				id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at
			) VALUES (?, ?, 'rename_speaker', ?, ?, ?, 'pending_review', ?, ?, ?)
		`, uuid.NewV7().String(), u.SessionID, string(payloadBytes), diffPreview, reason, source, string(baseBytes), nowStr); err != nil {
			return created, fmt.Errorf("insert retroactive rename draft: %w", err)
		}
		created++
	}
	return created, nil
}

type retroactiveDraftState struct {
	hasExternalPending   bool
	hasVoiceprintPending bool
	pipelineDraftIDs     []string
	llmHint              *LLMHint
	rejectedNames        map[string]bool
	rejectedSelf         bool
}

func inspectRetroactiveDraftStateTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, speakerLabel, selfSpeakerID string,
) (retroactiveDraftState, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, status, source, payload_json, reason
		FROM edit_drafts
		WHERE session_id = ? AND edit_type = 'rename_speaker' AND status IN ('pending_review', 'rejected')
		ORDER BY created_at DESC, id DESC
	`, sessionID)
	if err != nil {
		return retroactiveDraftState{}, fmt.Errorf("query drafts for retroactive match: %w", err)
	}
	defer rows.Close()

	st := retroactiveDraftState{
		rejectedNames: make(map[string]bool),
	}
	for rows.Next() {
		var id, status, source, payloadJSON, reason string
		if err := rows.Scan(&id, &status, &source, &payloadJSON, &reason); err != nil {
			return retroactiveDraftState{}, err
		}
		var p RenameSpeakerDraftPayload
		if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
			continue
		}
		if strings.TrimSpace(p.SpeakerLabel) != speakerLabel {
			continue
		}
		name := strings.TrimSpace(p.DisplayName)
		if status == "rejected" {
			if name != "" {
				st.rejectedNames[name] = true
			}
			if isSelfDraftPayload(p, selfSpeakerID) {
				st.rejectedSelf = true
			}
			continue
		}
		switch source {
		case "pipeline":
			st.pipelineDraftIDs = append(st.pipelineDraftIDs, id)
			if st.llmHint == nil && name != "" {
				st.llmHint = &LLMHint{
					DisplayName: name,
					Reason:      reason,
				}
			}
		case "voiceprint", "hybrid":
			st.hasVoiceprintPending = true
		default:
			st.hasExternalPending = true
		}
	}
	return st, rows.Err()
}

func isSelfDraftPayload(p RenameSpeakerDraftPayload, selfSpeakerID string) bool {
	if selfSpeakerID != "" && strings.TrimSpace(p.SpeakerID) == selfSpeakerID {
		return true
	}
	name := strings.TrimSpace(p.DisplayName)
	return name == stats.SelfDisplayName || name == stats.SelfSpeakerLabel
}
