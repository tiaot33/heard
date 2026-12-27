package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

const manualChunkReembedTimeout = 15 * time.Second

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
		Term:     db.CollapseHotwordWhitespace(term),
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
// keeps FTS5 indexed via SQLite triggers, refreshes overlapping semantic_chunks text/vectors,
// and mines short replacement pairs into hotword_suggestions.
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
	type touchedChunk struct {
		id   string
		text string
	}
	var (
		out           EditTranscriptSegmentOutput
		updatedChunks []touchedChunk
	)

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
			segStartMs   int64
			segEndMs     int64
			rawText      string
			oldCorrected string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT id, start_ms, end_ms, text, corrected_text
			FROM transcript_segments
			WHERE session_id = ? AND seq = ?
			ORDER BY id ASC
			LIMIT 1
		`, sessionID, seq).Scan(&segID, &segStartMs, &segEndMs, &rawText, &oldCorrected)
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

		if beforeEffective != "" && beforeEffective != trimmed {
			cRows, err := tx.QueryContext(ctx, `
				SELECT id, text
				FROM semantic_chunks
				WHERE session_id = ?
				  AND start_ms <= ?
				  AND end_ms >= ?
				ORDER BY chunk_index ASC, id ASC
			`, sessionID, segEndMs, segStartMs)
			if err != nil {
				return fmt.Errorf("query overlapping semantic chunks for %s/%d: %w", sessionID, seq, err)
			}
			for cRows.Next() {
				var cid, ctext string
				if err := cRows.Scan(&cid, &ctext); err != nil {
					_ = cRows.Close()
					return fmt.Errorf("scan overlapping semantic chunk: %w", err)
				}
				if strings.Contains(ctext, beforeEffective) {
					updatedChunks = append(updatedChunks, touchedChunk{
						id:   cid,
						text: strings.ReplaceAll(ctext, beforeEffective, trimmed),
					})
				}
			}
			if err := cRows.Err(); err != nil {
				_ = cRows.Close()
				return fmt.Errorf("iterate overlapping semantic chunks: %w", err)
			}
			if err := cRows.Close(); err != nil {
				return fmt.Errorf("close overlapping semantic chunks: %w", err)
			}
			for _, ch := range updatedChunks {
				if _, err := tx.ExecContext(ctx, `
					UPDATE semantic_chunks SET text = ? WHERE id = ?
				`, ch.text, ch.id); err != nil {
					return fmt.Errorf("refresh semantic chunk text %s: %w", ch.id, err)
				}
			}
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

	// Best-effort re-embedding of the 1-2 touched semantic chunks so semantic search
	// reflects the edited text immediately without failing the save if embedder is offline.
	if len(updatedChunks) > 0 && s.searcher != nil {
		if embedder := s.searcher.CurrentEmbedder(); embedder != nil {
			embCtx, cancel := context.WithTimeout(ctx, manualChunkReembedTimeout)
			defer cancel()
			texts := make([]string, len(updatedChunks))
			for i, ch := range updatedChunks {
				texts[i] = ch.text
			}
			if embRes, embErr := embedder.Embed(embCtx, texts); embErr == nil && len(embRes.Vectors) == len(updatedChunks) {
				_ = s.store.WriteTx(ctx, func(tx *sql.Tx) error {
					for i, ch := range updatedChunks {
						vec := embRes.Vectors[i]
						if len(vec) == 0 {
							continue
						}
						blob := voiceprint.EncodeVectorBlob(vec)
						if len(blob) == 0 {
							continue
						}
						if _, err := tx.ExecContext(ctx, `
							UPDATE semantic_chunks
							SET embedding_model = ?, embedding_dim = ?, embedding_blob = ?
							WHERE id = ? AND text = ?
						`, strings.TrimSpace(embRes.Model), len(vec), blob, ch.id, ch.text); err != nil {
							return err
						}
					}
					return nil
				})
			}
		}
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
