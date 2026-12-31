package service

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/stats"
	"github.com/tiaot33/heard/apps/server/internal/transcriptsplit"
)

const NewSpeakerSentinel = "__new__"

type RestoreSessionRawOutput struct {
	SessionID              string                 `json:"session_id"`
	RestoredFromRaw        bool                   `json:"restored_from_raw"`
	SegmentCount           int                    `json:"segment_count"`
	SelfParticipated       bool                   `json:"self_participated"`
	DetachedVerifiedCount  int                    `json:"detached_verified_count,omitzero"`
	RemovedUnconfirmedTags []string               `json:"removed_unconfirmed_tags,omitempty"`
	VoiceprintEnqueued     bool                   `json:"voiceprint_enqueued,omitzero"`
	CancelledLeases        []db.CancelledJobLease `json:"-"`
}

type SplitTranscriptPartInput struct {
	Text         string `json:"text"`
	SpeakerLabel string `json:"speaker_label"`
}

type SplitTranscriptSegmentInput struct {
	Parts                     []SplitTranscriptPartInput `json:"parts"`
	SplitAnchor               string                     `json:"split_anchor,omitempty"`
	ExpectedTranscriptVersion string                     `json:"expected_transcript_version,omitempty"`
}

type SplitTranscriptSegmentPart struct {
	Seq            int    `json:"seq"`
	SpeakerLabel   string `json:"speaker_label"`
	Speaker        string `json:"speaker,omitempty"`
	StartMs        int64  `json:"start_ms"`
	EndMs          int64  `json:"end_ms"`
	Text           string `json:"text"`
	SourceRawID    int64  `json:"source_raw_id,omitzero"`
	RefinementKind string `json:"refinement_kind"`
	WordAligned    bool   `json:"word_aligned,omitzero"`
}

type SplitTranscriptSegmentOutput struct {
	SessionID          string                       `json:"session_id"`
	SourceSeq          int                          `json:"source_seq"`
	SourceRawID        int64                        `json:"source_raw_id,omitzero"`
	Parts              []SplitTranscriptSegmentPart `json:"parts"`
	SelfParticipated   bool                         `json:"self_participated"`
	VoiceprintEnqueued bool                         `json:"voiceprint_enqueued,omitzero"`
	CancelledLeases    []db.CancelledJobLease       `json:"-"`
}

func aggregateSessionStatsCallback(durationMs int64, segs []db.TranscriptSegment) (string, []db.SessionSpeaker, error) {
	sessStats, spkStats := stats.Aggregate(durationMs, segs)
	b, err := json.Marshal(sessStats)
	if err != nil {
		return "", nil, fmt.Errorf("marshal session stats: %w", err)
	}
	speakers := make([]db.SessionSpeaker, len(spkStats))
	for i, sp := range spkStats {
		speakers[i] = db.SessionSpeaker{
			SpeakerLabel:   sp.SpeakerLabel,
			DisplayName:    sp.DisplayName,
			TalkDurationMs: sp.TalkDurationMs,
			TurnCount:      sp.TurnCount,
			TalkRatio:      sp.TalkRatio,
		}
	}
	return string(b), speakers, nil
}

func checkNoActiveNonVoiceprintJobTx(ctx context.Context, tx *sql.Tx, sessionID, action string) error {
	var hasActiveJob bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM jobs
			WHERE session_id = ?
			  AND job_type != 'voiceprint'
			  AND status IN ('queued', 'processing')
		)
	`, sessionID).Scan(&hasActiveJob); err != nil {
		return fmt.Errorf("check active jobs before %s: %w", action, err)
	}
	if hasActiveJob {
		return fmt.Errorf("session %q has an active processing job; wait for processing to finish before %s: %w", sessionID, action, ErrConflict)
	}
	return nil
}

func loadAssetTrackInfoTx(ctx context.Context, tx *sql.Tx, assetID string) (channelLayout string, chunkIndex int, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE(channel_layout, ''), chunk_index
		FROM audio_assets
		WHERE id = ?
	`, assetID).Scan(&channelLayout, &chunkIndex)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("load audio asset track info (%s): %w", assetID, err)
	}
	return strings.TrimSpace(channelLayout), chunkIndex, nil
}

func isDualTrackSegment(channelLayout, channel string) bool {
	return channelLayout == "dual_me_remote" || channel == "left" || channel == "right"
}

func loadSessionKnownSpeakerLabelsTx(ctx context.Context, tx *sql.Tx, sessionID string) (allowed map[string]bool, allUsed map[string]bool, err error) {
	allowed = make(map[string]bool)
	allUsed = make(map[string]bool)

	scanInto := func(query string, intoAllowed bool) error {
		rows, qErr := tx.QueryContext(ctx, query, sessionID)
		if qErr != nil {
			return qErr
		}
		for rows.Next() {
			var lbl string
			if sErr := rows.Scan(&lbl); sErr != nil {
				_ = rows.Close()
				return sErr
			}
			lbl = strings.TrimSpace(lbl)
			if lbl == "" {
				continue
			}
			allUsed[lbl] = true
			if intoAllowed {
				allowed[lbl] = true
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		return rows.Close()
	}

	if err := scanInto(`SELECT DISTINCT speaker_label FROM session_speakers WHERE session_id = ?`, true); err != nil {
		return nil, nil, fmt.Errorf("load session_speakers labels (%s): %w", sessionID, err)
	}
	if err := scanInto(`SELECT DISTINCT speaker_label FROM transcript_segments WHERE session_id = ?`, true); err != nil {
		return nil, nil, fmt.Errorf("load transcript_segments labels (%s): %w", sessionID, err)
	}
	if err := scanInto(`SELECT DISTINCT speaker_label FROM raw_transcript_segments WHERE session_id = ?`, false); err != nil {
		return nil, nil, fmt.Errorf("load raw_transcript_segments labels (%s): %w", sessionID, err)
	}
	if err := scanInto(`SELECT DISTINCT speaker_label FROM speaker_embeddings WHERE session_id = ?`, false); err != nil {
		return nil, nil, fmt.Errorf("load speaker_embeddings labels (%s): %w", sessionID, err)
	}
	return allowed, allUsed, nil
}

func allocateNextCanonicalSpeakerLabel(chunkIndex int, used map[string]bool) string {
	maxNum := -1
	for lbl := range used {
		if _, n, ok := db.SplitSpeakerPrefixAndNum(lbl); ok && n > maxNum {
			maxNum = n
		}
	}
	prefix := ""
	if chunkIndex > 0 {
		prefix = fmt.Sprintf("c%d_", chunkIndex)
	}
	for nextNum := maxNum + 1; ; nextNum++ {
		cand := fmt.Sprintf("%sspk_%d", prefix, nextNum)
		if used[cand] {
			continue
		}
		used[cand] = true
		return cand
	}
}

func validateAndResolveManualSpeakerLabel(
	rawTarget string,
	seg db.TranscriptSegment,
	dualTrack bool,
	chunkIndex int,
	allowed map[string]bool,
	used map[string]bool,
) (string, error) {
	if !utf8.ValidString(rawTarget) {
		return "", validationErrorf("speaker_label must be valid UTF-8")
	}
	for _, r := range rawTarget {
		if unicode.IsControl(r) {
			return "", validationErrorf("speaker_label must not contain control characters")
		}
	}
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return "", validationErrorf("speaker_label must not be empty")
	}

	if dualTrack {
		if seg.Channel == "left" {
			if target != seg.SpeakerLabel {
				return "", validationErrorf("dual-track left channel (%s) speaker cannot be reassigned", stats.SelfSpeakerLabel)
			}
			return target, nil
		}
		if target == stats.SelfSpeakerLabel {
			return "", validationErrorf("dual-track right channel cannot be assigned to %s", stats.SelfSpeakerLabel)
		}
	} else if target == stats.SelfSpeakerLabel {
		return "", validationErrorf("single-track sessions cannot use literal speaker_label %s", stats.SelfSpeakerLabel)
	}

	if target == NewSpeakerSentinel {
		return allocateNextCanonicalSpeakerLabel(chunkIndex, used), nil
	}
	if !allowed[target] {
		return "", validationErrorf("unknown speaker_label %q (must be an existing session speaker label or %q)", target, NewSpeakerSentinel)
	}
	return target, nil
}

func lookupSessionSpeakerDisplayNameTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel string) string {
	var displayName string
	if err := tx.QueryRowContext(ctx, `
		SELECT display_name FROM session_speakers WHERE session_id = ? AND speaker_label = ?
	`, sessionID, speakerLabel).Scan(&displayName); err == nil && strings.TrimSpace(displayName) != "" {
		return strings.TrimSpace(displayName)
	}
	return speakerLabel
}

// HasCorrectedTranscriptSegments reports whether any active segment in the
// session currently carries a non-empty corrected_text (used by the Web UI to
// display the restore action on legacy text-corrected sessions without a
// persisted refinement_summary_json).
func (s *Service) HasCorrectedTranscriptSegments(ctx context.Context, sessionID string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false, nil
	}
	var exists bool
	if err := s.store.Reader().QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM transcript_segments
			WHERE session_id = ? AND corrected_text != ''
		)
	`, sessionID).Scan(&exists); err != nil {
		return false, fmt.Errorf("check corrected transcript segments (%s): %w", sessionID, err)
	}
	return exists, nil
}

// RestoreSessionRawTranscript atomically restores a session's active transcript
// back to its immutable raw_transcript_segments baseline (or clears legacy
// corrected_text idempotently), reconciles stats/session_speakers/FTS5/self_participated,
// resets unconfirmed voiceprint state when segment structure changed, and
// incrementally re-embeds changed semantic_chunks.
func (s *Service) RestoreSessionRawTranscript(ctx context.Context, sessionID string) (RestoreSessionRawOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return RestoreSessionRawOutput{}, validationErrorf("session_id is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	var (
		out           RestoreSessionRawOutput
		chunksToEmbed []chunkToEmbed
	)

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
			}
			return fmt.Errorf("check session %s for raw restore: %w", sessionID, err)
		}

		if err := checkNoActiveNonVoiceprintJobTx(ctx, tx, sessionID, "restoring raw transcript"); err != nil {
			return err
		}

		beforeSig, err := db.ComputeSessionStructureSignatureTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		beforeVPHash, err := db.ComputeVoiceprintTranscriptHashTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}

		dbRes, err := db.RestoreSessionRawTranscriptTx(ctx, tx, sessionID, aggregateSessionStatsCallback, nowStr)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
			}
			if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
				return &ValidationError{Msg: valErr.Msg}
			}
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET correction_mode = '',
			    updated_at = ?
			WHERE id = ?
		`, nowStr, sessionID); err != nil {
			return fmt.Errorf("clear correction_mode after raw restore (%s): %w", sessionID, err)
		}

		afterSig, err := db.ComputeSessionStructureSignatureTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		afterVPHash, err := db.ComputeVoiceprintTranscriptHashTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}

		var vpRes db.ResetSessionVoiceprintResult
		if beforeSig != afterSig {
			vpRes, err = db.ResetSessionVoiceprintAfterStructuralChangeTx(ctx, tx, sessionID, nowStr, db.ResetSessionVoiceprintOptions{
				EnqueueNew: s.voiceprintEnabled(),
			})
			if err != nil {
				return err
			}
		} else if beforeVPHash != afterVPHash {
			// Text-only restore re-inserted rows with new autoincrement IDs, invalidating
			// any in-flight voiceprint job's snapshot hash. Supersede and re-enqueue only
			// when a voiceprint job is currently active so idle sessions avoid extra work.
			vpRes, err = db.ReenqueueActiveVoiceprintAfterIDChurnTx(ctx, tx, sessionID, nowStr, s.voiceprintEnabled())
			if err != nil {
				return err
			}
		}

		participated, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, s.voiceprintModelID(), nowStr)
		if err != nil {
			return err
		}

		rebuilt, err := rebuildSessionSemanticChunksTx(ctx, tx, sessionID, nowStr)
		if err != nil {
			return err
		}
		chunksToEmbed = rebuilt

		out = RestoreSessionRawOutput{
			SessionID:              dbRes.SessionID,
			RestoredFromRaw:        dbRes.RestoredFromRaw,
			SegmentCount:           dbRes.SegmentCount,
			SelfParticipated:       participated,
			DetachedVerifiedCount:  dbRes.DetachedVerifiedCount + vpRes.DetachedVerifiedCount,
			RemovedUnconfirmedTags: dbRes.RemovedUnconfirmedTags,
			VoiceprintEnqueued:     vpRes.Enqueued,
			CancelledLeases:        vpRes.CancelledLeases,
		}
		return nil
	}); err != nil {
		return RestoreSessionRawOutput{}, err
	}

	s.reembedChangedChunks(ctx, sessionID, chunksToEmbed)
	return out, nil
}

// EditTranscriptSegmentWithInput updates corrected_text and/or speaker_label on
// a single active transcript segment while preserving immutable raw baselines,
// enforcing dual-track and single-track speaker boundaries, refreshing stats /
// session_speakers / FTS5 / semantic_chunks, and triggering concurrent-safe
// voiceprint self-healing when speaker attribution changes.
func (s *Service) EditTranscriptSegmentWithInput(ctx context.Context, sessionID string, seq int, in EditTranscriptSegmentInput) (EditTranscriptSegmentOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return EditTranscriptSegmentOutput{}, validationErrorf("session_id is required")
	}
	if seq < 0 {
		return EditTranscriptSegmentOutput{}, validationErrorf("seq must be a non-negative integer")
	}
	if in.CorrectedText == nil && in.SpeakerLabel == nil {
		return EditTranscriptSegmentOutput{}, validationErrorf("at least one of corrected_text or speaker_label is required")
	}

	var trimmedText string
	if in.CorrectedText != nil {
		if !utf8.ValidString(*in.CorrectedText) {
			return EditTranscriptSegmentOutput{}, validationErrorf("corrected_text must be valid UTF-8")
		}
		trimmedText = strings.TrimSpace(*in.CorrectedText)
		if trimmedText == "" {
			return EditTranscriptSegmentOutput{}, validationErrorf("corrected_text must not be empty")
		}
		for _, r := range trimmedText {
			if unicode.IsControl(r) && r != '\n' && r != '\t' {
				return EditTranscriptSegmentOutput{}, validationErrorf("corrected_text must not contain control characters")
			}
		}
	}

	nowStr := db.FormatTimestamp(s.now())
	var (
		out           EditTranscriptSegmentOutput
		chunksToEmbed []chunkToEmbed
	)

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkNoActiveNonVoiceprintJobTx(ctx, tx, sessionID, "editing transcript"); err != nil {
			return err
		}
		if expectedVer := strings.TrimSpace(in.ExpectedTranscriptVersion); expectedVer != "" {
			curVer, err := db.ComputeTranscriptVersionTx(ctx, tx, sessionID)
			if err != nil {
				return err
			}
			if curVer != expectedVer {
				return fmt.Errorf("transcript structure changed since page load (expected version %q, got %q); refresh and retry: %w", expectedVer, curVer, ErrConflict)
			}
		}

		var (
			seg             db.TranscriptSegment
			manualEditedInt int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms,
			       text, corrected_text, confidence, source_raw_id, refinement_kind, manual_edited, created_at
			FROM transcript_segments
			WHERE session_id = ? AND seq = ?
			ORDER BY id ASC
			LIMIT 1
		`, sessionID, seq).Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("transcript segment seq=%d in session %q: %w", seq, sessionID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("load transcript segment %s/%d: %w", sessionID, seq, err)
		}
		seg.ManualEdited = manualEditedInt != 0

		nextSpeaker := seg.SpeakerLabel
		speakerChanged := false
		if in.SpeakerLabel != nil {
			channelLayout, chunkIndex, err := loadAssetTrackInfoTx(ctx, tx, seg.AssetID)
			if err != nil {
				return err
			}
			dualTrack := isDualTrackSegment(channelLayout, seg.Channel)
			allowed, used, err := loadSessionKnownSpeakerLabelsTx(ctx, tx, sessionID)
			if err != nil {
				return err
			}
			resolved, err := validateAndResolveManualSpeakerLabel(*in.SpeakerLabel, seg, dualTrack, chunkIndex, allowed, used)
			if err != nil {
				return err
			}
			nextSpeaker = resolved
			speakerChanged = nextSpeaker != seg.SpeakerLabel
		}

		// Lazily freeze pure ASR raw_transcript_segments before persisting manual edits
		// so one-click restore and refinement summary stay deterministic for legacy sessions too.
		if err := db.EnsureAssetRawSnapshotTx(ctx, tx, sessionID, seg.AssetID); err != nil {
			return err
		}

		beforeEffective := cmp.Or(strings.TrimSpace(seg.CorrectedText), strings.TrimSpace(seg.Text))
		nextEffective := beforeEffective
		nextStoredCorrected := seg.CorrectedText
		textChanged := false
		if in.CorrectedText != nil {
			nextEffective = trimmedText
			textChanged = beforeEffective != trimmedText
			if trimmedText == strings.TrimSpace(seg.Text) {
				nextStoredCorrected = ""
			} else {
				nextStoredCorrected = trimmedText
			}
		}

		nextRefinementKind := seg.RefinementKind
		if speakerChanged &&
			seg.RefinementKind != db.RefinementKindSplit &&
			seg.RefinementKind != db.RefinementKindManualSplit {
			nextRefinementKind = db.RefinementKindManualSpeaker
		}

		// Keep split refinement_kind intact on pure text edits (and split speaker reassignments)
		// while always marking orthogonal manual_edited = 1.
		if _, err := tx.ExecContext(ctx, `
			UPDATE transcript_segments
			SET corrected_text = ?,
			    speaker_label = ?,
			    refinement_kind = ?,
			    manual_edited = 1
			WHERE id = ?
		`, nextStoredCorrected, nextSpeaker, nextRefinementKind, seg.ID); err != nil {
			return fmt.Errorf("update transcript_segments %d: %w", seg.ID, err)
		}

		var vpRes db.ResetSessionVoiceprintResult
		if speakerChanged {
			if _, err := db.ReconcileSessionStatsAndSpeakersTx(ctx, tx, sessionID, aggregateSessionStatsCallback, nowStr); err != nil {
				return err
			}
			vpRes, err = db.ResetSessionVoiceprintAfterStructuralChangeTx(ctx, tx, sessionID, nowStr, db.ResetSessionVoiceprintOptions{
				EnqueueNew: s.voiceprintEnabled(),
			})
			if err != nil {
				return err
			}
			if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, s.voiceprintModelID(), nowStr); err != nil {
				return err
			}
		}

		if textChanged || speakerChanged {
			rebuilt, err := rebuildSessionSemanticChunksTx(ctx, tx, sessionID, nowStr)
			if err != nil {
				return err
			}
			chunksToEmbed = rebuilt
		}

		if _, _, err := db.RecomputeSessionRefinementSummaryTx(ctx, tx, sessionID, nowStr); err != nil {
			return err
		}

		var candidates []db.CorrectionGlossaryHit
		if in.CorrectedText != nil {
			candidates = db.ExtractHotwordCandidatesFromDiff(beforeEffective, nextEffective)
			if len(candidates) > 0 {
				if err := db.RecordCorrectionGlossaryHitsTx(ctx, tx, sessionID, candidates, nowStr); err != nil {
					return err
				}
			}
		}

		out = EditTranscriptSegmentOutput{
			SessionID:           sessionID,
			Seq:                 seq,
			SpeakerLabel:        nextSpeaker,
			Speaker:             lookupSessionSpeakerDisplayNameTx(ctx, tx, sessionID, nextSpeaker),
			Text:                nextEffective,
			RawText:             seg.Text,
			RefinementKind:      nextRefinementKind,
			ManualEdited:        true,
			ExtractedCandidates: len(candidates),
			VoiceprintEnqueued:  vpRes.Enqueued,
			CancelledLeases:     vpRes.CancelledLeases,
		}
		return nil
	}); err != nil {
		return EditTranscriptSegmentOutput{}, err
	}

	s.reembedChangedChunks(ctx, sessionID, chunksToEmbed)
	return out, nil
}

// SplitTranscriptSegment splits a single active transcript segment into exactly
// two sub-segments using pre-split texts (never UTF-16 cursor offsets), aligning
// timestamps via SplitSegmentTimestamps (or proportional fallback when
// corrected_text != ”), atomically replacing the active row, reindexing seq,
// updating stats/session_speakers/self_participated/FTS5/semantic_chunks, and
// triggering concurrent-safe voiceprint self-healing.
func (s *Service) SplitTranscriptSegment(ctx context.Context, sessionID string, seq int, in SplitTranscriptSegmentInput) (SplitTranscriptSegmentOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SplitTranscriptSegmentOutput{}, validationErrorf("session_id is required")
	}
	if seq < 0 {
		return SplitTranscriptSegmentOutput{}, validationErrorf("seq must be a non-negative integer")
	}
	if len(in.Parts) != 2 {
		return SplitTranscriptSegmentOutput{}, validationErrorf("split requires exactly 2 parts, got %d", len(in.Parts))
	}

	if !utf8.ValidString(in.SplitAnchor) {
		return SplitTranscriptSegmentOutput{}, validationErrorf("split_anchor must be valid UTF-8")
	}
	for _, r := range in.SplitAnchor {
		if unicode.IsControl(r) {
			return SplitTranscriptSegmentOutput{}, validationErrorf("split_anchor must not contain control characters")
		}
	}
	splitAnchor := strings.TrimSpace(in.SplitAnchor)

	partTexts := make([]string, 2)
	for i, p := range in.Parts {
		if !utf8.ValidString(p.Text) {
			return SplitTranscriptSegmentOutput{}, validationErrorf("parts[%d].text must be valid UTF-8", i)
		}
		trimmed := strings.TrimSpace(p.Text)
		if trimmed == "" {
			return SplitTranscriptSegmentOutput{}, validationErrorf("parts[%d].text must not be empty", i)
		}
		for _, r := range trimmed {
			if unicode.IsControl(r) && r != '\t' {
				return SplitTranscriptSegmentOutput{}, validationErrorf("parts[%d].text must not contain control characters", i)
			}
		}
		partTexts[i] = trimmed
	}

	nowStr := db.FormatTimestamp(s.now())
	var (
		out           SplitTranscriptSegmentOutput
		chunksToEmbed []chunkToEmbed
	)

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := checkNoActiveNonVoiceprintJobTx(ctx, tx, sessionID, "splitting transcript segment"); err != nil {
			return err
		}
		if expectedVer := strings.TrimSpace(in.ExpectedTranscriptVersion); expectedVer != "" {
			curVer, err := db.ComputeTranscriptVersionTx(ctx, tx, sessionID)
			if err != nil {
				return err
			}
			if curVer != expectedVer {
				return fmt.Errorf("transcript structure changed since page load (expected version %q, got %q); refresh and retry: %w", expectedVer, curVer, ErrConflict)
			}
		}

		var (
			seg             db.TranscriptSegment
			manualEditedInt int
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms,
			       text, corrected_text, confidence, COALESCE(words_json, ''),
			       source_raw_id, refinement_kind, manual_edited, created_at
			FROM transcript_segments
			WHERE session_id = ? AND seq = ?
			ORDER BY id ASC
			LIMIT 1
		`, sessionID, seq).Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.WordsJSON,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("transcript segment seq=%d in session %q: %w", seq, sessionID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("load transcript segment for split %s/%d: %w", sessionID, seq, err)
		}
		seg.ManualEdited = manualEditedInt != 0

		channelLayout, chunkIndex, err := loadAssetTrackInfoTx(ctx, tx, seg.AssetID)
		if err != nil {
			return err
		}
		dualTrack := isDualTrackSegment(channelLayout, seg.Channel)
		if dualTrack && seg.Channel == "left" {
			return validationErrorf("dual-track left channel (%s) segment cannot be split", stats.SelfSpeakerLabel)
		}
		if seg.StartMs < 0 || seg.EndMs-seg.StartMs < 2 {
			return validationErrorf("segment duration %dms is too short to split into 2 parts", seg.EndMs-seg.StartMs)
		}

		allowed, used, err := loadSessionKnownSpeakerLabelsTx(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		resolvedSpeakers := make([]string, 2)
		for i, p := range in.Parts {
			spk, err := validateAndResolveManualSpeakerLabel(p.SpeakerLabel, seg, dualTrack, chunkIndex, allowed, used)
			if err != nil {
				return err
			}
			resolvedSpeakers[i] = spk
		}

		// Lazily freeze pure ASR baseline before replacing the active row so split
		// children always link back to their immutable raw_transcript_segments row.
		if err := db.EnsureAssetRawSnapshotTx(ctx, tx, sessionID, seg.AssetID); err != nil {
			return err
		}
		var sourceRawID int64
		if err := tx.QueryRowContext(ctx, `SELECT source_raw_id FROM transcript_segments WHERE id = ?`, seg.ID).Scan(&sourceRawID); err != nil {
			return fmt.Errorf("reload source_raw_id for segment %d: %w", seg.ID, err)
		}

		// If the segment already had corrected_text != '', words_json is bound to the
		// old raw text; force effective-character proportional splitting to avoid
		// misaligned word timestamps.
		segForSplit := seg
		if strings.TrimSpace(seg.CorrectedText) != "" {
			segForSplit.WordsJSON = ""
		}
		timings, err := transcriptsplit.SplitSegmentTimestamps(segForSplit, []transcriptsplit.SplitPartInput{
			{Text: partTexts[0], SplitAnchor: splitAnchor},
			{Text: partTexts[1]},
		})
		if err != nil {
			if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
				return &ValidationError{Msg: valErr.Msg}
			}
			return err
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_segments WHERE id = ?`, seg.ID); err != nil {
			return fmt.Errorf("delete original segment %d for split: %w", seg.ID, err)
		}

		insertedIDs := make([]int64, 2)
		for i := range 2 {
			res, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (
					session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms,
					text, corrected_text, confidence, words_json,
					source_raw_id, refinement_kind, manual_edited, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, 1, ?)
			`,
				seg.SessionID, seg.AssetID, seg.Seq, resolvedSpeakers[i], seg.Channel,
				timings[i].StartMs, timings[i].EndMs,
				partTexts[i], seg.Confidence, timings[i].WordsJSON,
				sourceRawID, db.RefinementKindManualSplit, seg.CreatedAt,
			)
			if err != nil {
				return fmt.Errorf("insert split segment part %d: %w", i, err)
			}
			id, err := res.LastInsertId()
			if err != nil {
				return fmt.Errorf("read split segment part %d id: %w", i, err)
			}
			insertedIDs[i] = id
		}

		if err := db.ReindexTranscriptSegmentsTx(ctx, tx, sessionID); err != nil {
			return err
		}
		if _, err := db.ReconcileSessionStatsAndSpeakersTx(ctx, tx, sessionID, aggregateSessionStatsCallback, nowStr); err != nil {
			return err
		}
		if _, _, err := db.RecomputeSessionRefinementSummaryTx(ctx, tx, sessionID, nowStr); err != nil {
			return err
		}
		vpRes, err := db.ResetSessionVoiceprintAfterStructuralChangeTx(ctx, tx, sessionID, nowStr, db.ResetSessionVoiceprintOptions{
			EnqueueNew: s.voiceprintEnabled(),
		})
		if err != nil {
			return err
		}
		participated, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, s.voiceprintModelID(), nowStr)
		if err != nil {
			return err
		}
		rebuilt, err := rebuildSessionSemanticChunksTx(ctx, tx, sessionID, nowStr)
		if err != nil {
			return err
		}
		chunksToEmbed = rebuilt

		outParts := make([]SplitTranscriptSegmentPart, 2)
		for i := range 2 {
			var newSeq int
			if err := tx.QueryRowContext(ctx, `SELECT seq FROM transcript_segments WHERE id = ?`, insertedIDs[i]).Scan(&newSeq); err != nil {
				return fmt.Errorf("reload seq for split part %d: %w", i, err)
			}
			outParts[i] = SplitTranscriptSegmentPart{
				Seq:            newSeq,
				SpeakerLabel:   resolvedSpeakers[i],
				Speaker:        lookupSessionSpeakerDisplayNameTx(ctx, tx, sessionID, resolvedSpeakers[i]),
				StartMs:        timings[i].StartMs,
				EndMs:          timings[i].EndMs,
				Text:           partTexts[i],
				SourceRawID:    sourceRawID,
				RefinementKind: db.RefinementKindManualSplit,
				WordAligned:    timings[i].WordAligned,
			}
		}

		out = SplitTranscriptSegmentOutput{
			SessionID:          sessionID,
			SourceSeq:          seq,
			SourceRawID:        sourceRawID,
			Parts:              outParts,
			SelfParticipated:   participated,
			VoiceprintEnqueued: vpRes.Enqueued,
			CancelledLeases:    vpRes.CancelledLeases,
		}
		return nil
	}); err != nil {
		return SplitTranscriptSegmentOutput{}, err
	}

	s.reembedChangedChunks(ctx, sessionID, chunksToEmbed)
	return out, nil
}
