package db

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"fmt"
	"math"
	"strings"
)

const (
	// Thresholds aligned with voiceprint.DefaultLowThresh / DefaultHighThresh / DefaultMinMargin
	// used to identify pending rename_speaker drafts where [我] is still a plausible candidate.
	pendingSelfCandidateLowThreshold  = 0.55
	pendingSelfCandidateHighThreshold = 0.72
	pendingSelfCandidateCloseMinScore = 0.50
	pendingSelfCandidateCloseMargin   = 0.08
)

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// RecomputeSessionSelfParticipatedTx recomputes and persists sessions.self_participated
// using strict anti-false-folding rules:
//   - Any confirmed or auto-bound self speaker, or any [我] speech, always yields 1 (true).
//   - Sessions without effective remote speech stay 1 (never fold empty/queued sessions).
//   - Dual-track recordings (dual_me_remote) with remote speech and self_talk_ms == 0 yield 0.
//   - Mono/single-track recordings yield 0 ONLY when voiceprint recognition completed
//     (voiceprint_attempts.stage = 'done') AND a verified is_self=1 gallery exists for that
//     model_id AND self_talk_ms == 0 AND no pending_review rename_speaker draft still points
//     to [我] or lists [我] as a plausible/contested candidate; otherwise they stay 1.
func RecomputeSessionSelfParticipatedTx(ctx context.Context, tx *sql.Tx, sessionID, vpModelID, nowStr string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	vpModelID = strings.TrimSpace(vpModelID)
	if sessionID == "" {
		return true, nil
	}

	var curSelfParticipated int
	err := tx.QueryRowContext(ctx, `SELECT self_participated FROM sessions WHERE id = ?`, sessionID).Scan(&curSelfParticipated)
	if err == sql.ErrNoRows {
		return true, nil
	}
	if err != nil {
		return true, fmt.Errorf("load self_participated for session %s: %w", sessionID, err)
	}

	participated, err := computeSessionSelfParticipatedTx(ctx, tx, sessionID, vpModelID)
	if err != nil {
		return true, err
	}

	nextVal := 0
	if participated {
		nextVal = 1
	}
	if nextVal != curSelfParticipated {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET self_participated = ? WHERE id = ?
		`, nextVal, sessionID); err != nil {
			return participated, fmt.Errorf("update self_participated for session %s: %w", sessionID, err)
		}
	}
	return participated, nil
}

func computeSessionSelfParticipatedTx(ctx context.Context, tx *sql.Tx, sessionID, vpModelID string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ss.speaker_label, COALESCE(spk.is_self, 0), ss.talk_duration_ms, ss.turn_count, ss.resolution_source, ss.confirmed_at
		FROM session_speakers ss
		LEFT JOIN speakers spk ON spk.id = ss.speaker_id
		WHERE ss.session_id = ?
	`, sessionID)
	if err != nil {
		return true, fmt.Errorf("query session_speakers for self_participated %s: %w", sessionID, err)
	}

	var (
		selfTalkMs            int64
		selfTurns             int
		hasBoundSelf          bool
		remoteTalkMs          int64
		remoteTurns           int
		resolvedNonSelfLabels map[string]bool
	)
	for rows.Next() {
		var (
			label       string
			isSelfInt   int
			talkMs      int64
			turns       int
			resSource   string
			confirmedAt string
		)
		if err := rows.Scan(&label, &isSelfInt, &talkMs, &turns, &resSource, &confirmedAt); err != nil {
			_ = rows.Close()
			return true, fmt.Errorf("scan session_speaker for self_participated %s: %w", sessionID, err)
		}
		label = strings.TrimSpace(label)
		if label == SelfSpeakerLabel || isSelfInt != 0 {
			selfTalkMs += max(int64(0), talkMs)
			selfTurns += max(0, turns)
			if isSelfInt != 0 && label != SelfSpeakerLabel {
				// Explicit manual/voiceprint/hybrid binding of a remote label to is_self=1
				// always means the user participated even if talk_duration_ms was not yet aggregated.
				hasBoundSelf = true
			}
		} else {
			remoteTalkMs += max(int64(0), talkMs)
			remoteTurns += max(0, turns)
			if label != "" && (strings.TrimSpace(confirmedAt) != "" || strings.TrimSpace(resSource) == "dismissed") {
				if resolvedNonSelfLabels == nil {
					resolvedNonSelfLabels = make(map[string]bool)
				}
				resolvedNonSelfLabels[label] = true
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return true, fmt.Errorf("iterate session_speakers for self_participated %s: %w", sessionID, err)
	}
	if err := rows.Close(); err != nil {
		return true, fmt.Errorf("close session_speakers for self_participated %s: %w", sessionID, err)
	}

	if hasBoundSelf || selfTalkMs > 0 || selfTurns > 0 {
		return true, nil
	}

	// Fallback check against transcript_segments in case session_speakers has not been populated yet.
	var (
		hasSelfSeg   bool
		hasRemoteSeg bool
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT
			EXISTS(
				SELECT 1 FROM transcript_segments
				WHERE session_id = ?
				  AND speaker_label = ?
				  AND (end_ms > start_ms OR TRIM(COALESCE(NULLIF(corrected_text, ''), text)) != '')
			),
			EXISTS(
				SELECT 1 FROM transcript_segments
				WHERE session_id = ?
				  AND speaker_label != ?
				  AND (end_ms > start_ms OR TRIM(COALESCE(NULLIF(corrected_text, ''), text)) != '')
			)
	`, sessionID, SelfSpeakerLabel, sessionID, SelfSpeakerLabel).Scan(&hasSelfSeg, &hasRemoteSeg); err != nil {
		return true, fmt.Errorf("check transcript_segments for self_participated %s: %w", sessionID, err)
	}
	if hasSelfSeg {
		return true, nil
	}

	// Count active remote transcript segments even when session_speakers only holds
	// zeroed/confirmed legacy rows (e.g. after relabeling spk_0 -> spk_1 during refinement).
	hasRemoteSpeech := remoteTalkMs > 0 || remoteTurns > 0 || hasRemoteSeg
	if !hasRemoteSpeech {
		// Never fold sessions that have no effective remote speech yet.
		return true, nil
	}

	var isDualTrack bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM audio_assets
			WHERE session_id = ? AND role = 'primary' AND channel_layout = 'dual_me_remote'
		)
	`, sessionID).Scan(&isDualTrack); err != nil {
		return true, fmt.Errorf("check dual_me_remote for self_participated %s: %w", sessionID, err)
	}
	if isDualTrack {
		return false, nil
	}

	// Single-track / mono recording: fold ONLY if voiceprint completed cleanly ('done')
	// AND a verified is_self=1 voiceprint gallery exists for that exact model_id
	// AND no unreviewed rename_speaker draft still suggests [我] as a plausible candidate.
	var vpVerifiedSelfGallery bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM voiceprint_attempts va
			WHERE va.session_id = ?
			  AND va.stage = 'done'
			  AND (? = '' OR va.model_id = ?)
			  AND EXISTS (
				SELECT 1
				FROM speaker_embeddings e
				JOIN speakers spk ON spk.id = e.speaker_id
				WHERE e.model_id = va.model_id
				  AND e.verified = 1
				  AND spk.is_self = 1
			  )
		)
	`, sessionID, vpModelID, vpModelID).Scan(&vpVerifiedSelfGallery); err != nil {
		return true, fmt.Errorf("check voiceprint self gallery for self_participated %s: %w", sessionID, err)
	}
	if !vpVerifiedSelfGallery {
		return true, nil
	}

	hasPendingSelf, err := hasPendingSelfCandidateDraft(ctx, tx, sessionID, resolvedNonSelfLabels)
	if err != nil {
		return true, err
	}
	if hasPendingSelf {
		return true, nil
	}
	return false, nil
}

type pendingSelfRenamePayload struct {
	SpeakerLabel string  `json:"speaker_label"`
	DisplayName  string  `json:"display_name"`
	SpeakerID    string  `json:"speaker_id"`
	Confidence   float64 `json:"confidence"`
	Conflict     bool    `json:"conflict"`
	LLMHint      string  `json:"llm_hint"`
	Candidates   []struct {
		SpeakerID   string  `json:"speaker_id"`
		DisplayName string  `json:"display_name"`
		IsSelf      bool    `json:"is_self"`
		Score       float64 `json:"score"`
	} `json:"candidates"`
}

func loadSelfSpeakerIdentity(ctx context.Context, q sqlQueryer) (map[string]bool, map[string]bool, error) {
	selfIDs := make(map[string]bool)
	selfNames := map[string]bool{
		SelfDisplayName:  true,
		SelfSpeakerLabel: true,
	}
	rows, err := q.QueryContext(ctx, `SELECT id, display_name FROM speakers WHERE is_self = 1`)
	if err != nil {
		return nil, nil, fmt.Errorf("query canonical self speakers: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, nil, fmt.Errorf("scan canonical self speaker: %w", err)
		}
		if id = strings.TrimSpace(id); id != "" {
			selfIDs[id] = true
		}
		if name = strings.TrimSpace(name); name != "" {
			selfNames[name] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("iterate canonical self speakers: %w", err)
	}
	return selfIDs, selfNames, nil
}

func isSelfCandidateDraftPayload(payloadJSON string, selfIDs, selfNames, resolvedNonSelfLabels map[string]bool) bool {
	var p pendingSelfRenamePayload
	if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
		return false
	}
	if lbl := strings.TrimSpace(p.SpeakerLabel); lbl != "" && resolvedNonSelfLabels[lbl] {
		return false
	}
	if spkID := strings.TrimSpace(p.SpeakerID); spkID != "" && selfIDs[spkID] {
		return true
	}
	if name := strings.TrimSpace(p.DisplayName); name != "" && selfNames[name] {
		return true
	}
	if p.Conflict {
		if hint := strings.TrimSpace(p.LLMHint); hint != "" && selfNames[hint] {
			return true
		}
	}
	if len(p.Candidates) == 0 {
		return false
	}

	bestScore := 0.0
	if !math.IsNaN(p.Confidence) && !math.IsInf(p.Confidence, 0) && p.Confidence > bestScore {
		bestScore = p.Confidence
	}
	for _, c := range p.Candidates {
		if !math.IsNaN(c.Score) && !math.IsInf(c.Score, 0) && c.Score > bestScore {
			bestScore = c.Score
		}
	}
	for _, c := range p.Candidates {
		if math.IsNaN(c.Score) || math.IsInf(c.Score, 0) {
			continue
		}
		isSelfCand := c.IsSelf ||
			(strings.TrimSpace(c.SpeakerID) != "" && selfIDs[strings.TrimSpace(c.SpeakerID)]) ||
			(strings.TrimSpace(c.DisplayName) != "" && selfNames[strings.TrimSpace(c.DisplayName)])
		if !isSelfCand {
			continue
		}
		// Contested runner-up within voiceprint margin of #1 (e.g. noisy dining audio 0.55 vs 0.53).
		if c.Score+1e-9 >= pendingSelfCandidateCloseMinScore && bestScore-c.Score <= pendingSelfCandidateCloseMargin+1e-9 {
			return true
		}
		// Self itself cleared the voiceprint draft threshold while #1 is not yet high-confidence.
		if c.Score+1e-9 >= pendingSelfCandidateLowThreshold && bestScore < pendingSelfCandidateHighThreshold-1e-9 {
			return true
		}
	}
	return false
}

func hasPendingSelfCandidateDraft(ctx context.Context, q sqlQueryer, sessionID string, resolvedNonSelfLabels map[string]bool) (bool, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT payload_json
		FROM edit_drafts
		WHERE session_id = ?
		  AND edit_type = 'rename_speaker'
		  AND status = 'pending_review'
	`, sessionID)
	if err != nil {
		return false, fmt.Errorf("query pending rename_speaker drafts for self_participated %s: %w", sessionID, err)
	}
	var payloads []string
	for rows.Next() {
		var payloadJSON string
		if err := rows.Scan(&payloadJSON); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan pending rename_speaker draft for self_participated %s: %w", sessionID, err)
		}
		payloads = append(payloads, payloadJSON)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate pending rename_speaker drafts for self_participated %s: %w", sessionID, err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close pending rename_speaker drafts for self_participated %s: %w", sessionID, err)
	}
	if len(payloads) == 0 {
		return false, nil
	}

	selfIDs, selfNames, err := loadSelfSpeakerIdentity(ctx, q)
	if err != nil {
		return false, err
	}
	for _, raw := range payloads {
		if isSelfCandidateDraftPayload(raw, selfIDs, selfNames, resolvedNonSelfLabels) {
			return true, nil
		}
	}
	return false, nil
}

// reconcileFoldedMonoSessionsWithPendingSelfDrafts restores self_participated = 1
// during schema initialization for any mono session that was previously folded to 0
// while still carrying an unreviewed rename_speaker draft suggesting [我] as a plausible
// candidate. Idempotent and safe to run on every Open().
func reconcileFoldedMonoSessionsWithPendingSelfDrafts(ctx context.Context, conn *sql.Conn) (int64, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT DISTINCT s.id
		FROM sessions s
		JOIN edit_drafts d
		  ON d.session_id = s.id
		 AND d.edit_type = 'rename_speaker'
		 AND d.status = 'pending_review'
		WHERE s.self_participated = 0
		  AND NOT EXISTS (
			SELECT 1 FROM audio_assets a
			WHERE a.session_id = s.id
			  AND a.role = 'primary'
			  AND a.channel_layout = 'dual_me_remote'
		  )
	`)
	if err != nil {
		return 0, fmt.Errorf("query folded mono sessions with pending rename drafts: %w", err)
	}
	var candidateSessionIDs []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan folded mono session id: %w", err)
		}
		candidateSessionIDs = append(candidateSessionIDs, sid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("iterate folded mono session ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close folded mono session ids: %w", err)
	}
	if len(candidateSessionIDs) == 0 {
		return 0, nil
	}

	selfIDs, selfNames, err := loadSelfSpeakerIdentity(ctx, conn)
	if err != nil {
		return 0, err
	}

	var restored int64
	for _, sid := range candidateSessionIDs {
		spRows, err := conn.QueryContext(ctx, `
			SELECT ss.speaker_label, COALESCE(spk.is_self, 0), ss.resolution_source, ss.confirmed_at
			FROM session_speakers ss
			LEFT JOIN speakers spk ON spk.id = ss.speaker_id
			WHERE ss.session_id = ?
		`, sid)
		if err != nil {
			return restored, fmt.Errorf("query session_speakers during self_participated reconcile %s: %w", sid, err)
		}
		var (
			resolvedNonSelf map[string]bool
			hasBoundSelf    bool
		)
		for spRows.Next() {
			var (
				lbl, resSource, confirmedAt string
				isSelfInt                   int
			)
			if err := spRows.Scan(&lbl, &isSelfInt, &resSource, &confirmedAt); err != nil {
				_ = spRows.Close()
				return restored, fmt.Errorf("scan session_speaker during self_participated reconcile %s: %w", sid, err)
			}
			lbl = strings.TrimSpace(lbl)
			if lbl == SelfSpeakerLabel || isSelfInt != 0 {
				hasBoundSelf = true
				continue
			}
			if lbl != "" && (strings.TrimSpace(confirmedAt) != "" || strings.TrimSpace(resSource) == "dismissed") {
				if resolvedNonSelf == nil {
					resolvedNonSelf = make(map[string]bool)
				}
				resolvedNonSelf[lbl] = true
			}
		}
		if err := spRows.Err(); err != nil {
			_ = spRows.Close()
			return restored, fmt.Errorf("iterate session_speakers during self_participated reconcile %s: %w", sid, err)
		}
		if err := spRows.Close(); err != nil {
			return restored, fmt.Errorf("close session_speakers during self_participated reconcile %s: %w", sid, err)
		}

		shouldRestore := hasBoundSelf
		if !shouldRestore {
			dRows, err := conn.QueryContext(ctx, `
				SELECT payload_json
				FROM edit_drafts
				WHERE session_id = ?
				  AND edit_type = 'rename_speaker'
				  AND status = 'pending_review'
			`, sid)
			if err != nil {
				return restored, fmt.Errorf("query pending drafts during self_participated reconcile %s: %w", sid, err)
			}
			for dRows.Next() {
				var raw string
				if err := dRows.Scan(&raw); err != nil {
					_ = dRows.Close()
					return restored, fmt.Errorf("scan pending draft during self_participated reconcile %s: %w", sid, err)
				}
				if isSelfCandidateDraftPayload(raw, selfIDs, selfNames, resolvedNonSelf) {
					shouldRestore = true
					break
				}
			}
			if err := dRows.Err(); err != nil {
				_ = dRows.Close()
				return restored, fmt.Errorf("iterate pending drafts during self_participated reconcile %s: %w", sid, err)
			}
			if err := dRows.Close(); err != nil {
				return restored, fmt.Errorf("close pending drafts during self_participated reconcile %s: %w", sid, err)
			}
		}

		if shouldRestore {
			res, err := conn.ExecContext(ctx, `UPDATE sessions SET self_participated = 1 WHERE id = ? AND self_participated = 0`, sid)
			if err != nil {
				return restored, fmt.Errorf("restore self_participated for session %s: %w", sid, err)
			}
			n, _ := res.RowsAffected()
			restored += n
		}
	}
	return restored, nil
}

// RestoreFoldedMonoSessionsWithoutSelfGalleryTx restores self_participated = 1 on any
// mono session that was previously folded (self_participated = 0) when no verified
// is_self = 1 voiceprint gallery backs its completed voiceprint_attempts anymore
// (e.g. after unbinding or deleting the last verified [我] sample).
func RestoreFoldedMonoSessionsWithoutSelfGalleryTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	res, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET self_participated = 1
		WHERE self_participated = 0
		  AND NOT EXISTS (
			SELECT 1 FROM audio_assets a
			WHERE a.session_id = sessions.id
			  AND a.role = 'primary'
			  AND a.channel_layout = 'dual_me_remote'
		  )
		  AND NOT EXISTS (
			SELECT 1
			FROM voiceprint_attempts va
			WHERE va.session_id = sessions.id
			  AND va.stage = 'done'
			  AND EXISTS (
				SELECT 1
				FROM speaker_embeddings e
				JOIN speakers spk ON spk.id = e.speaker_id
				WHERE e.model_id = va.model_id
				  AND e.verified = 1
				  AND spk.is_self = 1
			  )
		  )
	`)
	if err != nil {
		return 0, fmt.Errorf("restore folded mono sessions without self gallery: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
