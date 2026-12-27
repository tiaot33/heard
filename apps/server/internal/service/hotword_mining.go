package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

type AcceptHotwordSuggestionOutput struct {
	Accepted bool          `json:"accepted"`
	Term     string        `json:"term"`
	Added    int           `json:"added"`
	Total    int           `json:"total"`
	Hotwords []HotwordItem `json:"hotwords"`
}

func (s *Service) AcceptHotwordSuggestion(ctx context.Context, term string) (AcceptHotwordSuggestionOutput, error) {
	added, rows, err := s.store.AcceptHotwordSuggestion(ctx, term, s.now())
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return AcceptHotwordSuggestionOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return AcceptHotwordSuggestionOutput{}, fmt.Errorf("accept hotword suggestion: %w", err)
	}
	items := toHotwordItems(rows)
	return AcceptHotwordSuggestionOutput{
		Accepted: true,
		Term:     strings.TrimSpace(term),
		Added:    added,
		Total:    len(items),
		Hotwords: items,
	}, nil
}

func (s *Service) IgnoreHotwordSuggestion(ctx context.Context, term string) error {
	if err := s.store.IgnoreHotwordSuggestion(ctx, term, s.now()); err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return &ValidationError{Msg: valErr.Msg}
		}
		return fmt.Errorf("ignore hotword suggestion: %w", err)
	}
	return nil
}

type EditTranscriptSegmentOutput struct {
	SessionID           string `json:"session_id"`
	Seq                 int    `json:"seq"`
	Text                string `json:"text"`
	RawText             string `json:"raw_text"`
	ExtractedCandidates int    `json:"extracted_candidates,omitzero"`
}

// EditTranscriptSegment updates only transcript_segments.corrected_text (never mutating raw ASR text),
// keeps FTS5 indexed via SQLite triggers, and mines short replacement pairs into hotword_suggestions.
func (s *Service) EditTranscriptSegment(ctx context.Context, sessionID string, seq int, correctedText string) (EditTranscriptSegmentOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return EditTranscriptSegmentOutput{}, validationErrorf("session_id is required")
	}
	if seq < 0 {
		return EditTranscriptSegmentOutput{}, validationErrorf("seq must be a non-negative integer")
	}
	if !utf8.ValidString(correctedText) {
		return EditTranscriptSegmentOutput{}, validationErrorf("corrected_text must be valid UTF-8")
	}
	trimmed := strings.TrimSpace(correctedText)
	if trimmed == "" {
		return EditTranscriptSegmentOutput{}, validationErrorf("corrected_text must not be empty")
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return EditTranscriptSegmentOutput{}, validationErrorf("corrected_text must not contain control characters")
		}
	}

	nowStr := db.FormatTimestamp(s.now())
	var out EditTranscriptSegmentOutput

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var hasActiveJob bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM jobs
				WHERE session_id = ?
				  AND job_type != 'voiceprint'
				  AND status IN ('queued', 'processing')
			)
		`, sessionID).Scan(&hasActiveJob); err != nil {
			return fmt.Errorf("check active jobs before transcript edit: %w", err)
		}
		if hasActiveJob {
			return fmt.Errorf("session %q has an active processing job; wait for processing to finish before editing transcript: %w", sessionID, ErrConflict)
		}

		var (
			segID        int64
			rawText      string
			oldCorrected string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, text, corrected_text
			FROM transcript_segments
			WHERE session_id = ? AND seq = ?
			ORDER BY id ASC
			LIMIT 1
		`, sessionID, seq).Scan(&segID, &rawText, &oldCorrected)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("transcript segment seq=%d in session %q: %w", seq, sessionID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("load transcript segment %s/%d: %w", sessionID, seq, err)
		}

		beforeEffective := cmp.Or(strings.TrimSpace(oldCorrected), strings.TrimSpace(rawText))
		nextStored := trimmed
		if trimmed == strings.TrimSpace(rawText) {
			nextStored = ""
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE transcript_segments
			SET corrected_text = ?
			WHERE id = ?
		`, nextStored, segID); err != nil {
			return fmt.Errorf("update transcript_segments.corrected_text %d: %w", segID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET updated_at = ? WHERE id = ?
		`, nowStr, sessionID); err != nil {
			return fmt.Errorf("touch session %s after transcript edit: %w", sessionID, err)
		}

		candidates := db.ExtractHotwordCandidatesFromDiff(beforeEffective, trimmed)
		if len(candidates) > 0 {
			if err := db.RecordCorrectionGlossaryHitsTx(ctx, tx, sessionID, candidates, nowStr); err != nil {
				return err
			}
		}

		out = EditTranscriptSegmentOutput{
			SessionID:           sessionID,
			Seq:                 seq,
			Text:                trimmed,
			RawText:             rawText,
			ExtractedCandidates: len(candidates),
		}
		return nil
	}); err != nil {
		return EditTranscriptSegmentOutput{}, err
	}
	return out, nil
}

func recordManualHotwordDiffTx(ctx context.Context, tx *sql.Tx, sessionID, before, after, nowStr string) error {
	candidates := db.ExtractHotwordCandidatesFromDiff(before, after)
	if len(candidates) == 0 {
		return nil
	}
	return db.RecordCorrectionGlossaryHitsTx(ctx, tx, sessionID, candidates, nowStr)
}
