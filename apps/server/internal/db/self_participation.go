package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// RecomputeSessionSelfParticipatedTx recomputes and persists sessions.self_participated
// using strict anti-false-folding rules:
//   - Any confirmed or auto-bound self speaker, or any [我] speech, always yields 1 (true).
//   - Sessions without effective remote speech stay 1 (never fold empty/queued sessions).
//   - Dual-track recordings (dual_me_remote) with remote speech and self_talk_ms == 0 yield 0.
//   - Mono/single-track recordings yield 0 ONLY when voiceprint recognition completed
//     (voiceprint_attempts.stage = 'done') AND a verified is_self=1 gallery exists for that
//     model_id AND self_talk_ms == 0; otherwise they stay 1.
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
		SELECT ss.speaker_label, COALESCE(spk.is_self, 0), ss.talk_duration_ms, ss.turn_count, ss.resolution_source
		FROM session_speakers ss
		LEFT JOIN speakers spk ON spk.id = ss.speaker_id
		WHERE ss.session_id = ?
	`, sessionID)
	if err != nil {
		return true, fmt.Errorf("query session_speakers for self_participated %s: %w", sessionID, err)
	}

	var (
		selfTalkMs        int64
		selfTurns         int
		hasBoundSelf      bool
		remoteTalkMs      int64
		remoteTurns       int
		hasSpeakerRows    bool
	)
	for rows.Next() {
		var (
			label      string
			isSelfInt  int
			talkMs     int64
			turns      int
			resSource  string
		)
		if err := rows.Scan(&label, &isSelfInt, &talkMs, &turns, &resSource); err != nil {
			_ = rows.Close()
			return true, fmt.Errorf("scan session_speaker for self_participated %s: %w", sessionID, err)
		}
		hasSpeakerRows = true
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

	hasRemoteSpeech := remoteTalkMs > 0 || remoteTurns > 0 || (!hasSpeakerRows && hasRemoteSeg)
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
	// AND a verified is_self=1 voiceprint gallery exists for that exact model_id.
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
	if vpVerifiedSelfGallery {
		return false, nil
	}
	return true, nil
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
