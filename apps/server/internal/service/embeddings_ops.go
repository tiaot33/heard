package service

import (
	"context"
	"fmt"

	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type EmbeddingStatusOutput struct {
	Enabled                 bool   `json:"enabled"`
	Model                   string `json:"model"`
	TotalDoneSessions       int    `json:"total_done_sessions"`
	IndexedSessions         int    `json:"indexed_sessions"`
	MissingVectorSessions   int    `json:"missing_vector_sessions"`
	StaleModelSessions      int    `json:"stale_model_sessions"`
	PendingBackfillSessions int    `json:"pending_backfill_sessions"`
	IndexedChunks           int    `json:"indexed_chunks"`
	TotalChunks             int    `json:"total_chunks"`
	ActiveJobs              int    `json:"active_jobs"`
	FailedJobs              int    `json:"failed_jobs"`
}

type EmbeddingBackfillOutput struct {
	Model         string `json:"model"`
	Force         bool   `json:"force"`
	EnqueuedCount int    `json:"enqueued_count"`
	SkippedCount  int    `json:"skipped_count"`
}

func (s *Service) currentEmbeddingProvider() (provider.EmbeddingProvider, string) {
	if s == nil || s.searcher == nil {
		return nil, ""
	}
	emb := s.searcher.CurrentEmbedder()
	if emb == nil {
		return nil, ""
	}
	return emb, provider.EmbeddingModelName(emb)
}

func (s *Service) GetEmbeddingStatus(ctx context.Context) (EmbeddingStatusOutput, error) {
	emb, model := s.currentEmbeddingProvider()
	counts, err := s.store.CountEmbeddingStats(ctx, model)
	if err != nil {
		return EmbeddingStatusOutput{}, err
	}
	return EmbeddingStatusOutput{
		Enabled:                 emb != nil,
		Model:                   model,
		TotalDoneSessions:       counts.TotalDoneSessions,
		IndexedSessions:         counts.IndexedSessions,
		MissingVectorSessions:   counts.MissingVectorSessions,
		StaleModelSessions:      counts.StaleModelSessions,
		PendingBackfillSessions: counts.PendingBackfillSessions,
		IndexedChunks:           counts.IndexedChunks,
		TotalChunks:             counts.TotalChunks,
		ActiveJobs:              counts.ActiveJobs,
		FailedJobs:              counts.FailedJobs,
	}, nil
}

func (s *Service) TriggerEmbeddingBackfill(ctx context.Context, force bool) (EmbeddingBackfillOutput, error) {
	emb, model := s.currentEmbeddingProvider()
	if emb == nil {
		return EmbeddingBackfillOutput{}, fmt.Errorf("embedding provider is not configured; enable embedding in config.yaml first: %w", ErrConflict)
	}
	res, err := s.store.EnqueueEmbeddingBackfill(ctx, model, force, s.now())
	if err != nil {
		return EmbeddingBackfillOutput{}, err
	}
	return EmbeddingBackfillOutput{
		Model:         model,
		Force:         force,
		EnqueuedCount: res.EnqueuedCount,
		SkippedCount:  res.SkippedCount,
	}, nil
}
