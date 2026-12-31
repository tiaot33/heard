package service

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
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

type EditTranscriptSegmentInput struct {
	CorrectedText             *string
	SpeakerLabel              *string
	ExpectedTranscriptVersion string
}

type EditTranscriptSegmentOutput struct {
	SessionID           string                 `json:"session_id"`
	Seq                 int                    `json:"seq"`
	SpeakerLabel        string                 `json:"speaker_label"`
	Speaker             string                 `json:"speaker,omitempty"`
	Text                string                 `json:"text"`
	RawText             string                 `json:"raw_text"`
	RefinementKind      string                 `json:"refinement_kind,omitempty"`
	ManualEdited        bool                   `json:"manual_edited,omitzero"`
	ExtractedCandidates int                    `json:"extracted_candidates,omitzero"`
	VoiceprintEnqueued  bool                   `json:"voiceprint_enqueued,omitzero"`
	CancelledLeases     []db.CancelledJobLease `json:"-"`
}

// EditTranscriptSegment updates only transcript_segments.corrected_text (never mutating raw ASR text),
// keeps FTS5 indexed via SQLite triggers, deterministically rebuilds semantic_chunks from the updated
// segments (reusing embeddings for unchanged chunks and re-embedding only changed chunks),
// and mines short replacement pairs into hotword_suggestions.
func (s *Service) EditTranscriptSegment(ctx context.Context, sessionID string, seq int, correctedText string) (EditTranscriptSegmentOutput, error) {
	return s.EditTranscriptSegmentWithInput(ctx, sessionID, seq, EditTranscriptSegmentInput{
		CorrectedText: &correctedText,
	})
}

func (s *Service) reembedChangedChunks(ctx context.Context, sessionID string, chunksToEmbed []chunkToEmbed) {
	if len(chunksToEmbed) == 0 || s.searcher == nil {
		return
	}
	embedder := s.searcher.CurrentEmbedder()
	if embedder == nil {
		return
	}
	embCtx, cancel := context.WithTimeout(ctx, manualChunkReembedTimeout)
	defer cancel()
	texts := make([]string, len(chunksToEmbed))
	for i, ch := range chunksToEmbed {
		texts[i] = ch.text
	}
	embStart := time.Now()
	embRes, embErr := embedder.Embed(embCtx, texts)
	provName, modelName := resolveProviderIdentity(embedder)
	status, errCode := provider.ClassifyUsageError(embErr)
	latencyMs := embRes.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = time.Since(embStart).Milliseconds()
	}
	s.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID:       sessionID,
		Stage:           db.UsageStageEmbedding,
		Provider:        cmp.Or(embRes.Usage.Provider, provName, "openai_compat"),
		Model:           cmp.Or(embRes.Usage.Model, embRes.Model, modelName),
		InputTokens:     embRes.Usage.InputTokens,
		OutputTokens:    embRes.Usage.OutputTokens,
		ReasoningTokens: embRes.Usage.ReasoningTokens,
		CachedTokens:    embRes.Usage.CachedTokens,
		LatencyMs:       latencyMs,
		Status:          status,
		ErrorCode:       errCode,
	})
	if embErr == nil && len(embRes.Vectors) == len(chunksToEmbed) {
		_ = s.store.WriteTx(ctx, func(tx *sql.Tx) error {
			for i, ch := range chunksToEmbed {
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

type chunkToEmbed struct {
	id   string
	text string
}

// rebuildSessionSemanticChunksTx deterministically rebuilds semantic_chunks from the session's
// updated transcript_segments when semantic_chunks already exist. Chunks whose rebuilt text
// matches an existing chunk verbatim reuse its stored embedding; only chunks with changed text
// are returned for best-effort re-embedding.
func rebuildSessionSemanticChunksTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) ([]chunkToEmbed, error) {
	type prevChunk struct {
		id    string
		model string
		dim   int
		blob  []byte
	}
	prevRows, err := tx.QueryContext(ctx, `
		SELECT id, text, embedding_model, embedding_dim, embedding_blob
		FROM semantic_chunks
		WHERE session_id = ?
		ORDER BY chunk_index ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load existing semantic chunks for %s: %w", sessionID, err)
	}
	prevByText := make(map[string][]prevChunk)
	existingCount := 0
	for prevRows.Next() {
		var (
			pc   prevChunk
			text string
		)
		if err := prevRows.Scan(&pc.id, &text, &pc.model, &pc.dim, &pc.blob); err != nil {
			_ = prevRows.Close()
			return nil, fmt.Errorf("scan existing semantic chunk for %s: %w", sessionID, err)
		}
		existingCount++
		prevByText[text] = append(prevByText[text], pc)
	}
	if err := prevRows.Err(); err != nil {
		_ = prevRows.Close()
		return nil, fmt.Errorf("iterate existing semantic chunks for %s: %w", sessionID, err)
	}
	if err := prevRows.Close(); err != nil {
		return nil, fmt.Errorf("close existing semantic chunks for %s: %w", sessionID, err)
	}
	if existingCount == 0 {
		return nil, nil
	}

	segRows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load transcript segments for chunk rebuild %s: %w", sessionID, err)
	}
	var segments []db.TranscriptSegment
	for segRows.Next() {
		var seg db.TranscriptSegment
		if err := segRows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.CreatedAt,
		); err != nil {
			_ = segRows.Close()
			return nil, fmt.Errorf("scan transcript segment for chunk rebuild %s: %w", sessionID, err)
		}
		segments = append(segments, seg)
	}
	if err := segRows.Err(); err != nil {
		_ = segRows.Close()
		return nil, fmt.Errorf("iterate transcript segments for chunk rebuild %s: %w", sessionID, err)
	}
	if err := segRows.Close(); err != nil {
		return nil, fmt.Errorf("close transcript segments for chunk rebuild %s: %w", sessionID, err)
	}

	spRows, err := tx.QueryContext(ctx, `
		SELECT speaker_label, display_name
		FROM session_speakers
		WHERE session_id = ? AND TRIM(display_name) != ''
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load display names for chunk rebuild %s: %w", sessionID, err)
	}
	displayNames := make(map[string]string)
	for spRows.Next() {
		var lbl, dn string
		if err := spRows.Scan(&lbl, &dn); err != nil {
			_ = spRows.Close()
			return nil, fmt.Errorf("scan display name for chunk rebuild %s: %w", sessionID, err)
		}
		displayNames[lbl] = dn
	}
	if err := spRows.Err(); err != nil {
		_ = spRows.Close()
		return nil, fmt.Errorf("iterate display names for chunk rebuild %s: %w", sessionID, err)
	}
	if err := spRows.Close(); err != nil {
		return nil, fmt.Errorf("close display names for chunk rebuild %s: %w", sessionID, err)
	}

	newChunks := db.BuildSemanticChunksWithDisplayNames(sessionID, segments, displayNames, db.DefaultMinChunkRunes, db.DefaultMaxChunkRunes, nowStr)
	var toEmbed []chunkToEmbed
	for i := range newChunks {
		if list := prevByText[newChunks[i].Text]; len(list) > 0 {
			reused := list[0]
			prevByText[newChunks[i].Text] = list[1:]
			newChunks[i].ID = reused.id
			newChunks[i].EmbeddingModel = reused.model
			newChunks[i].EmbeddingDim = reused.dim
			newChunks[i].EmbeddingBlob = reused.blob
			continue
		}
		toEmbed = append(toEmbed, chunkToEmbed{id: newChunks[i].ID, text: newChunks[i].Text})
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_chunks WHERE session_id = ?`, sessionID); err != nil {
		return nil, fmt.Errorf("delete old semantic chunks for %s: %w", sessionID, err)
	}
	if len(newChunks) > 0 {
		stmt, err := tx.PrepareContext(ctx, `
			INSERT INTO semantic_chunks (
				id, session_id, chunk_index, start_ms, end_ms,
				speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`)
		if err != nil {
			return nil, fmt.Errorf("prepare rebuilt semantic chunk insert: %w", err)
		}
		defer stmt.Close()

		for _, ch := range newChunks {
			var blob any
			if len(ch.EmbeddingBlob) > 0 {
				blob = ch.EmbeddingBlob
			}
			if _, err := stmt.ExecContext(ctx,
				ch.ID, ch.SessionID, ch.ChunkIndex, ch.StartMs, ch.EndMs,
				ch.SpeakerLabelsJSON, ch.Text, ch.EmbeddingModel, ch.EmbeddingDim, blob, ch.CreatedAt,
			); err != nil {
				return nil, fmt.Errorf("insert rebuilt semantic chunk %d: %w", ch.ChunkIndex, err)
			}
		}
	}
	return toEmbed, nil
}

func recordManualHotwordDiffTx(ctx context.Context, tx *sql.Tx, sessionID, before, after, nowStr string) error {
	candidates := db.ExtractHotwordCandidatesFromDiff(before, after)
	if len(candidates) == 0 {
		return nil
	}
	return db.RecordCorrectionGlossaryHitsTx(ctx, tx, sessionID, candidates, nowStr)
}
