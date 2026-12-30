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
			SessionID:    row.SessionID,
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

	var (
		selfSpeakerID   string
		selfDisplayName string
	)
	_ = tx.QueryRowContext(ctx, `SELECT id, display_name FROM speakers WHERE is_self = 1 ORDER BY created_at ASC, id ASC LIMIT 1`).Scan(&selfSpeakerID, &selfDisplayName)

	unmatchedRows, err := db.ListUnmatchedEmbeddingsTx(ctx, tx, modelID)
	if err != nil {
		return 0, err
	}

	dualSessionCache := make(map[string]bool)
	isDualSession := func(sessID string) (bool, error) {
		if cached, ok := dualSessionCache[sessID]; ok {
			return cached, nil
		}
		var dual bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM audio_assets
				WHERE session_id = ? AND role = 'primary' AND channel_layout = 'dual_me_remote'
			)
		`, sessID).Scan(&dual); err != nil {
			return false, fmt.Errorf("check dual-track session %s for retroactive match: %w", sessID, err)
		}
		dualSessionCache[sessID] = dual
		return dual, nil
	}

	th := normalizeThresholds(thresholds)
	created := 0
	touchedSessions := make(map[string]bool)
	for _, u := range unmatchedRows {
		if u.SpeakerLabel == stats.SelfSpeakerLabel {
			continue
		}
		vec, decErr := DecodeVectorBlob(u.VectorBlob, u.Dim)
		if decErr != nil {
			continue
		}

		var (
			curSpeakerID        sql.NullString
			curDisplayName      string
			curResolutionSource string
			curConfirmedAt      string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT speaker_id, display_name, resolution_source, confirmed_at
			FROM session_speakers
			WHERE session_id = ? AND speaker_label = ?
		`, u.SessionID, u.SpeakerLabel).Scan(&curSpeakerID, &curDisplayName, &curResolutionSource, &curConfirmedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return created, fmt.Errorf("check session_speakers for retroactive match: %w", err)
		}
		if curConfirmedAt != "" || (curSpeakerID.Valid && strings.TrimSpace(curSpeakerID.String) != "") || curResolutionSource == "dismissed" {
			continue
		}

		draftState, err := inspectRetroactiveDraftStateTx(ctx, tx, u.SessionID, u.SpeakerLabel, selfSpeakerID, selfDisplayName, th)
		if err != nil {
			return created, err
		}
		if draftState.hasExternalPending {
			continue
		}

		effGallery := FilterGalleryExcludeSession(gallery, u.SessionID)
		isDual, err := isDualSession(u.SessionID)
		if err != nil {
			return created, err
		}
		if isDual {
			effGallery = FilterGalleryExcludeSelf(effGallery)
		}
		if len(effGallery) == 0 {
			continue
		}

		decision := EvaluateMatch(vec, u.SourceType, u.SpeechMs, effGallery, draftState.llmHint, th)
		if decision.Best == nil || (decision.Action != ActionDraftRename && decision.Action != ActionAutoBindSelf) {
			continue
		}
		if draftState.isRejectedCandidate(*decision.Best) {
			continue
		}

		// If a pending voiceprint/hybrid draft already exists, only replace it when
		// upgrading a non-high-confidence (low-score, low-margin, short-speech, or conflicted)
		// pending draft to high-confidence.
		if draftState.hasVoiceprintPending {
			canUpgrade := decision.HighConfidence && draftState.voiceprintNeedsUpgrade
			if !canUpgrade {
				continue
			}
			for _, vid := range draftState.voiceprintDraftIDs {
				if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, vid); err != nil {
					return created, fmt.Errorf("upgrade low-confidence voiceprint draft %s: %w", vid, err)
				}
			}
		}

		// On voiceprint vs LLM conflict, preserve the pending LLM pipeline draft so
		// the operator retains both candidates instead of losing the LLM proposal.
		if !decision.Conflict {
			for _, pid := range draftState.pipelineDraftIDs {
				if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, pid); err != nil {
					return created, fmt.Errorf("replace pipeline draft %s during retroactive match: %w", pid, err)
				}
			}
		}

		source := cmp.Or(decision.Attribution, "voiceprint")
		payload := RenameSpeakerDraftPayload{
			SpeakerLabel:   u.SpeakerLabel,
			DisplayName:    decision.Best.DisplayName,
			SpeakerID:      decision.Best.SpeakerID,
			Confidence:     decision.Best.Score,
			Margin:         decision.Margin,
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
		touchedSessions[u.SessionID] = true
		created++
	}
	for sessID := range touchedSessions {
		if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessID, modelID, nowStr); err != nil {
			return created, err
		}
	}
	return created, nil
}

type retroactiveDraftState struct {
	hasExternalPending     bool
	hasVoiceprintPending   bool
	voiceprintDraftIDs     []string
	voiceprintNeedsUpgrade bool
	pipelineDraftIDs       []string
	llmHint                *LLMHint
	rejectedSpeakerIDs     map[string]bool
	rejectedNames          map[string]bool
	rejectedSelf           bool
}

func isPendingVoiceprintDraftHighConfidence(p RenameSpeakerDraftPayload, th MatchThresholds) bool {
	if p.Conflict {
		return false
	}
	if p.Confidence < th.HighThreshold {
		return false
	}
	if p.SpeechMs > 0 && p.SpeechMs < MinEnrollableMs {
		return false
	}
	if len(p.Candidates) >= 2 {
		margin := p.Candidates[0].Score - p.Candidates[1].Score
		if margin+1e-9 < th.MinMargin {
			return false
		}
	} else if p.Margin > 0 && p.Margin+1e-9 < th.MinMargin {
		return false
	}
	return true
}

func (st retroactiveDraftState) isRejectedCandidate(cand MatchCandidate) bool {
	if cand.IsSelf && st.rejectedSelf {
		return true
	}
	if spkID := strings.TrimSpace(cand.SpeakerID); spkID != "" && st.rejectedSpeakerIDs[spkID] {
		return true
	}
	if name := strings.TrimSpace(cand.DisplayName); name != "" && st.rejectedNames[name] {
		return true
	}
	return false
}

func inspectRetroactiveDraftStateTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, speakerLabel, selfSpeakerID, selfDisplayName string,
	th MatchThresholds,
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
		rejectedSpeakerIDs: make(map[string]bool),
		rejectedNames:      make(map[string]bool),
	}
	hasHighConfVoiceprint := false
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
		spkID := strings.TrimSpace(p.SpeakerID)
		if status == "rejected" {
			if spkID != "" {
				st.rejectedSpeakerIDs[spkID] = true
			} else if name != "" {
				st.rejectedNames[name] = true
			}
			if isSelfDraftPayload(p, selfSpeakerID, selfDisplayName) {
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
			st.voiceprintDraftIDs = append(st.voiceprintDraftIDs, id)
			if isPendingVoiceprintDraftHighConfidence(p, th) {
				hasHighConfVoiceprint = true
			}
		default:
			st.hasExternalPending = true
		}
	}
	if st.hasVoiceprintPending && !hasHighConfVoiceprint {
		st.voiceprintNeedsUpgrade = true
	}
	return st, rows.Err()
}

func isSelfDraftPayload(p RenameSpeakerDraftPayload, selfSpeakerID, selfDisplayName string) bool {
	if selfSpeakerID != "" && strings.TrimSpace(p.SpeakerID) == selfSpeakerID {
		return true
	}
	name := strings.TrimSpace(p.DisplayName)
	if name == stats.SelfDisplayName || name == stats.SelfSpeakerLabel {
		return true
	}
	if selfDisplayName != "" && name == strings.TrimSpace(selfDisplayName) {
		return true
	}
	return false
}
