package service

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

type VoiceprintConfig struct {
	Enabled              bool
	EnabledFunc          func() bool
	Mode                 string
	ModelID              string
	ModelIDFunc          func() string
	StatusFunc           func() (enabled bool, modelID string)
	Extractor            voiceprint.Extractor
	Thresholds           voiceprint.MatchThresholds
	MaxSamplesPerSpeaker int
}

type Option func(*Service)

func WithLocation(loc *time.Location) Option {
	return func(s *Service) {
		if loc != nil {
			s.defaultLoc = loc
		}
	}
}

func normalizeServiceVoiceprintConfig(cfg VoiceprintConfig) VoiceprintConfig {
	if cfg.MaxSamplesPerSpeaker <= 0 {
		cfg.MaxSamplesPerSpeaker = voiceprint.DefaultMaxPerSpk
	}
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	if cfg.Mode == "" {
		cfg.Mode = "disabled"
	}
	cfg.ModelID = strings.TrimSpace(cfg.ModelID)
	return cfg
}

func WithVoiceprint(cfg VoiceprintConfig) Option {
	return func(s *Service) {
		s.vp = normalizeServiceVoiceprintConfig(cfg)
	}
}

func (s *Service) UpdateVoiceprint(cfg VoiceprintConfig) {
	if s == nil {
		return
	}
	norm := normalizeServiceVoiceprintConfig(cfg)
	s.vpMu.Lock()
	s.vp = norm
	s.vpMu.Unlock()
}

type voiceprintState struct {
	cfg     VoiceprintConfig
	enabled bool
	modelID string
}

func (st voiceprintState) maxSamplesPerSpeaker() int {
	if st.cfg.MaxSamplesPerSpeaker > 0 {
		return st.cfg.MaxSamplesPerSpeaker
	}
	return voiceprint.DefaultMaxPerSpk
}

// voiceprintSnapshot captures a consistent (enabled, modelID, cfg) tuple while
// holding s.vpMu.RLock() so UpdateVoiceprint cannot interleave with dynamic status
// evaluation, and StatusFunc reads monitor.Status() once. Lock order is strictly
// s.vpMu -> monitor.mu (LocalInferMonitor never acquires s.vpMu).
func (s *Service) voiceprintSnapshot() voiceprintState {
	s.vpMu.RLock()
	defer s.vpMu.RUnlock()

	vp := s.vp
	staticModelID := strings.TrimSpace(vp.ModelID)
	if vp.StatusFunc != nil {
		enabled, dynModelID := vp.StatusFunc()
		modelID := cmp.Or(strings.TrimSpace(dynModelID), staticModelID)
		if modelID == "" {
			enabled = false
		}
		if !enabled && staticModelID == "" {
			modelID = ""
		}
		return voiceprintState{
			cfg:     vp,
			enabled: enabled,
			modelID: modelID,
		}
	}

	modelID := staticModelID
	if vp.ModelIDFunc != nil {
		if id := strings.TrimSpace(vp.ModelIDFunc()); id != "" {
			modelID = id
		}
	}
	enabled := false
	if modelID != "" {
		if vp.EnabledFunc != nil {
			enabled = vp.EnabledFunc()
		} else {
			enabled = vp.Enabled
		}
	}
	if !enabled && staticModelID == "" {
		modelID = ""
	}
	return voiceprintState{
		cfg:     vp,
		enabled: enabled,
		modelID: modelID,
	}
}

func (s *Service) voiceprintModelID() string {
	return s.voiceprintSnapshot().modelID
}

func (s *Service) voiceprintEnabled() bool {
	return s.voiceprintSnapshot().enabled
}

func (s *Service) maxSamplesPerSpeaker() int {
	return s.voiceprintSnapshot().maxSamplesPerSpeaker()
}

func populateDraftVoiceprintMeta(item *EditDraftItem) {
	if item == nil || item.EditType != "rename_speaker" || strings.TrimSpace(item.PayloadJSON) == "" {
		return
	}
	var p voiceprint.RenameSpeakerDraftPayload
	if err := json.Unmarshal([]byte(item.PayloadJSON), &p); err != nil {
		return
	}
	if p.Confidence > 0 || p.SpeechMs > 0 || p.Conflict || len(p.Candidates) > 0 || p.SampleStartMs > 0 || p.SampleEndMs > 0 || p.SpeakerID != "" || p.Attribution != "" || p.LLMHint != "" {
		item.Voiceprint = &p
	}
}

type AssignSpeakerInput struct {
	DisplayName string
	SpeakerID   string
	MarkSelf    bool
	Unbind      bool
}

type SpeakerDirectoryItem struct {
	SpeakerID               string         `json:"speaker_id"`
	DisplayName             string         `json:"display_name"`
	IsSelf                  bool           `json:"is_self,omitzero"`
	Notes                   string         `json:"notes"`
	SessionCount            int            `json:"session_count"`
	VerifiedEmbeddingCount  int            `json:"verified_embedding_count"`
	EmbeddingsBySourceType  map[string]int `json:"embeddings_by_source_type"`
	CreatedAt               string         `json:"created_at"`
	UpdatedAt               string         `json:"updated_at"`
}

type UpdateSpeakerInput struct {
	DisplayName *string
	Notes       *string
}

type MergeSpeakersOutput struct {
	TargetSpeakerID          string `json:"target_speaker_id"`
	SourceSpeakerID          string `json:"source_speaker_id"`
	DisplayName              string `json:"display_name"`
	ReboundSessions          int    `json:"rebound_sessions"`
	ReboundEmbeddings        int    `json:"rebound_embeddings"`
	RetroactiveDraftsCreated int    `json:"retroactive_drafts_created,omitzero"`
}

type SpeakerEmbeddingItem struct {
	ID            string  `json:"id"`
	SpeakerID     string  `json:"speaker_id"`
	SessionID     string  `json:"session_id"`
	SessionTitle  string  `json:"session_title"`
	SpeakerLabel  string  `json:"speaker_label"`
	SourceType    string  `json:"source_type"`
	ModelID       string  `json:"model_id"`
	SpeechMs      int64   `json:"speech_ms"`
	QualityScore  float64 `json:"quality_score"`
	Verified      bool    `json:"verified"`
	SampleStartMs int64   `json:"sample_start_ms"`
	SampleEndMs   int64   `json:"sample_end_ms"`
	CreatedAt     string  `json:"created_at"`
}

type DeleteEmbeddingOutput struct {
	EmbeddingID string `json:"embedding_id"`
	Deleted     bool   `json:"deleted"`
}

type VoiceprintStatusOutput struct {
	Enabled                 bool                    `json:"enabled"`
	Mode                    string                  `json:"mode"`
	ModelID                 string                  `json:"model_id,omitempty"`
	Health                  voiceprint.HealthStatus `json:"health"`
	VerifiedEmbeddings      int                     `json:"verified_embeddings"`
	UnmatchedEmbeddings     int                     `json:"unmatched_embeddings"`
	PendingBackfillSessions int                     `json:"pending_backfill_sessions"`
	ActiveJobs              int                     `json:"active_jobs"`
	FailedJobs              int                     `json:"failed_jobs"`
}

type UnmatchedClustersOutput struct {
	Enabled              bool                          `json:"enabled"`
	ModelID              string                        `json:"model_id,omitempty"`
	Threshold            float64                       `json:"threshold"`
	TotalUnmatched       int                           `json:"total_unmatched"`
	PendingDraftSamples  int                           `json:"pending_draft_samples"`
	MultiSessionClusters int                           `json:"multi_session_clusters"`
	SingletonClusters    int                           `json:"singleton_clusters"`
	Clusters             []voiceprint.UnmatchedCluster `json:"clusters"`
}

func (s *Service) ListUnmatchedVoiceprintClusters(ctx context.Context) (UnmatchedClustersOutput, error) {
	vp := s.voiceprintSnapshot()
	if !vp.enabled || vp.modelID == "" {
		return UnmatchedClustersOutput{
			Enabled:  vp.enabled,
			ModelID:  vp.modelID,
			Clusters: []voiceprint.UnmatchedCluster{},
		}, nil
	}

	rows, err := s.store.ListUnmatchedEmbeddingsForClustering(ctx, vp.modelID)
	if err != nil {
		return UnmatchedClustersOutput{}, err
	}

	// Exclude (session_id, speaker_label) pairs that already have a pending_review
	// voiceprint/hybrid rename_speaker draft so newly generated retroactive drafts
	// immediately leave the "needs labeling" queue and flow into the Drafts tab.
	// Keep LLM speaker_hints (source='pipeline') and external hints in clusters so
	// cross-session semantic call-name recommendations can be aggregated onto the cluster.
	pendingByKey := make(map[[2]string]bool)
	dRows, err := s.store.Reader().QueryContext(ctx, `
		SELECT session_id, payload_json
		FROM edit_drafts
		WHERE edit_type = 'rename_speaker'
		  AND status = 'pending_review'
		  AND source IN ('voiceprint', 'hybrid')
	`)
	if err != nil {
		return UnmatchedClustersOutput{}, fmt.Errorf("query pending rename drafts for clusters: %w", err)
	}
	for dRows.Next() {
		var sessID, payloadJSON string
		if err := dRows.Scan(&sessID, &payloadJSON); err != nil {
			_ = dRows.Close()
			return UnmatchedClustersOutput{}, fmt.Errorf("scan pending rename draft for clusters: %w", err)
		}
		var p voiceprint.RenameSpeakerDraftPayload
		if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
			continue
		}
		lbl := strings.TrimSpace(p.SpeakerLabel)
		if sessID != "" && lbl != "" {
			pendingByKey[[2]string{sessID, lbl}] = true
		}
	}
	if err := dRows.Err(); err != nil {
		_ = dRows.Close()
		return UnmatchedClustersOutput{}, fmt.Errorf("iterate pending rename drafts for clusters: %w", err)
	}
	if err := dRows.Close(); err != nil {
		return UnmatchedClustersOutput{}, fmt.Errorf("close pending rename drafts for clusters: %w", err)
	}

	samples := make([]voiceprint.UnmatchedSample, 0, len(rows))
	pendingDraftSamples := 0
	for _, r := range rows {
		if pendingByKey[[2]string{r.SessionID, strings.TrimSpace(r.SpeakerLabel)}] {
			pendingDraftSamples++
			continue
		}
		vec, decErr := voiceprint.DecodeVectorBlob(r.VectorBlob, r.Dim)
		if decErr != nil {
			continue
		}
		samples = append(samples, voiceprint.UnmatchedSample{
			EmbeddingID:      r.ID,
			SessionID:        r.SessionID,
			SessionTitle:     r.SessionTitle,
			SessionStartedAt: r.SessionStartedAt,
			SpeakerLabel:     r.SpeakerLabel,
			SourceType:       r.SourceType,
			SpeechMs:         r.SpeechMs,
			QualityScore:     r.QualityScore,
			SampleStartMs:    r.SampleStartMs,
			SampleEndMs:      r.SampleEndMs,
			CreatedAt:        r.CreatedAt,
			Vector:           vec,
		})
	}

	summary := voiceprint.ClusterUnmatchedSamples(samples, vp.cfg.Thresholds)
	if len(summary.Clusters) > 0 {
		refs := make([]db.ClusterMemberRef, 0, len(samples))
		for _, cl := range summary.Clusters {
			for _, m := range cl.Members {
				refs = append(refs, db.ClusterMemberRef{
					ClusterID:    cl.ClusterID,
					SessionID:    m.SessionID,
					SpeakerLabel: m.SpeakerLabel,
				})
			}
		}
		if hintsByCluster, hintErr := s.store.AggregateClusterNameSuggestions(ctx, refs); hintErr == nil {
			for i := range summary.Clusters {
				cands := hintsByCluster[summary.Clusters[i].ClusterID]
				if len(cands) > 0 {
					top := cands[0]
					summary.Clusters[i].SuggestedName = &top
					summary.Clusters[i].NameCandidates = cands
				}
			}
		}
	}
	return UnmatchedClustersOutput{
		Enabled:              true,
		ModelID:              vp.modelID,
		Threshold:            summary.Threshold,
		TotalUnmatched:       summary.TotalSamples,
		PendingDraftSamples:  pendingDraftSamples,
		MultiSessionClusters: summary.MultiSessionClusters,
		SingletonClusters:    summary.SingletonClusters,
		Clusters:             summary.Clusters,
	}, nil
}

type VoiceprintBackfillOutput struct {
	EnqueuedCount int    `json:"enqueued_count"`
	SkippedCount  int    `json:"skipped_count"`
	ModelID       string `json:"model_id"`
}

type BatchReviewDraftsInput struct {
	DraftIDs []string
	Action   string
}

type BatchReviewFailure struct {
	DraftID string `json:"draft_id"`
	Error   string `json:"error"`
}

type BatchReviewDraftsOutput struct {
	Action                   string               `json:"action"`
	Processed                int                  `json:"processed"`
	Drafts                   []EditDraftItem      `json:"drafts"`
	Failed                   []BatchReviewFailure `json:"failed,omitempty"`
	RetroactiveDraftsCreated int                  `json:"retroactive_drafts_created,omitzero"`
}

func (s *Service) ListSpeakers(ctx context.Context) ([]SpeakerDirectoryItem, error) {
	tx, err := s.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin list speakers read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT spk.id, spk.display_name, spk.is_self, spk.notes, spk.created_at, spk.updated_at,
		       (SELECT COUNT(DISTINCT ss.session_id) FROM session_speakers ss WHERE ss.speaker_id = spk.id) AS sess_count
		FROM speakers spk
		ORDER BY spk.is_self DESC, sess_count DESC, spk.display_name ASC, spk.id ASC
	`)
	if err != nil {
		return nil, fmt.Errorf("query speakers directory: %w", err)
	}
	items := []SpeakerDirectoryItem{}
	idxByID := make(map[string]int)
	for rows.Next() {
		var (
			it        SpeakerDirectoryItem
			isSelfInt int
		)
		if err := rows.Scan(
			&it.SpeakerID, &it.DisplayName, &isSelfInt, &it.Notes, &it.CreatedAt, &it.UpdatedAt, &it.SessionCount,
		); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan speaker directory row: %w", err)
		}
		it.IsSelf = isSelfInt != 0
		it.EmbeddingsBySourceType = map[string]int{}
		idxByID[it.SpeakerID] = len(items)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate speaker directory: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close speaker directory: %w", err)
	}

	var (
		embRows *sql.Rows
		embErr  error
	)
	vpModelID := s.voiceprintModelID()
	if vpModelID != "" {
		embRows, embErr = tx.QueryContext(ctx, `
			SELECT speaker_id, source_type, COUNT(*)
			FROM speaker_embeddings
			WHERE verified = 1 AND speaker_id IS NOT NULL AND model_id = ?
			GROUP BY speaker_id, source_type
		`, vpModelID)
	} else {
		embRows, embErr = tx.QueryContext(ctx, `
			SELECT speaker_id, source_type, COUNT(*)
			FROM speaker_embeddings
			WHERE verified = 1 AND speaker_id IS NOT NULL
			GROUP BY speaker_id, source_type
		`)
	}
	if embErr != nil {
		return nil, fmt.Errorf("query speaker embedding counts: %w", embErr)
	}
	defer embRows.Close()

	for embRows.Next() {
		var (
			spkID, srcType string
			cnt            int
		)
		if err := embRows.Scan(&spkID, &srcType, &cnt); err != nil {
			return nil, fmt.Errorf("scan speaker embedding count: %w", err)
		}
		if idx, ok := idxByID[spkID]; ok {
			items[idx].VerifiedEmbeddingCount += cnt
			items[idx].EmbeddingsBySourceType[srcType] = cnt
		}
	}
	if err := embRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate speaker embedding counts: %w", err)
	}
	return items, nil
}

func (s *Service) UpdateSpeaker(ctx context.Context, speakerID string, in UpdateSpeakerInput) (SpeakerDirectoryItem, error) {
	speakerID = strings.TrimSpace(speakerID)
	if speakerID == "" {
		return SpeakerDirectoryItem{}, validationErrorf("speaker_id is required")
	}
	if in.DisplayName == nil && in.Notes == nil {
		return SpeakerDirectoryItem{}, validationErrorf("at least one of display_name or notes is required")
	}

	var newName string
	if in.DisplayName != nil {
		newName = strings.TrimSpace(*in.DisplayName)
		if newName == "" {
			return SpeakerDirectoryItem{}, validationErrorf("display_name must not be empty")
		}
	}

	nowStr := db.FormatTimestamp(s.now())
	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			curName string
			curNote string
		)
		if err := tx.QueryRowContext(ctx, `SELECT display_name, notes FROM speakers WHERE id = ?`, speakerID).Scan(&curName, &curNote); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("speaker %q: %w", speakerID, ErrNotFound)
			}
			return fmt.Errorf("load speaker %s: %w", speakerID, err)
		}
		nameToSave := curName
		if in.DisplayName != nil {
			nameToSave = newName
		}
		notesToSave := curNote
		if in.Notes != nil {
			notesToSave = strings.TrimSpace(*in.Notes)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE speakers SET display_name = ?, notes = ?, updated_at = ? WHERE id = ?
		`, nameToSave, notesToSave, nowStr, speakerID); err != nil {
			return fmt.Errorf("update speaker %s: %w", speakerID, err)
		}
		if in.DisplayName != nil && nameToSave != curName {
			type boundSessSpk struct {
				sessionID    string
				speakerLabel string
			}
			var bound []boundSessSpk
			bRows, err := tx.QueryContext(ctx, `
				SELECT session_id, speaker_label
				FROM session_speakers
				WHERE speaker_id = ?
			`, speakerID)
			if err != nil {
				return fmt.Errorf("query sessions bound to speaker %s: %w", speakerID, err)
			}
			for bRows.Next() {
				var b boundSessSpk
				if err := bRows.Scan(&b.sessionID, &b.speakerLabel); err != nil {
					_ = bRows.Close()
					return err
				}
				bound = append(bound, b)
			}
			if err := bRows.Err(); err != nil {
				_ = bRows.Close()
				return err
			}
			if err := bRows.Close(); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, `
				UPDATE session_speakers
				SET display_name = ?, updated_at = ?
				WHERE speaker_id = ?
			`, nameToSave, nowStr, speakerID); err != nil {
				return fmt.Errorf("sync session_speakers display_name for speaker %s: %w", speakerID, err)
			}

			for _, b := range bound {
				if err := db.RefreshSessionSemanticChunkSpeakerNameTx(ctx, tx, b.sessionID, b.speakerLabel, curName, nameToSave); err != nil {
					return err
				}
				if err := cleanupPendingRenameDraftsForSpeakerTx(ctx, tx, b.sessionID, b.speakerLabel, ""); err != nil {
					return err
				}
			}

			// Refresh pending rename_speaker drafts that reference this speaker_id so
			// approving them does not fail with 409 Conflict due to stale display_name.
			dRows, err := tx.QueryContext(ctx, `
				SELECT id, payload_json, base_snapshot
				FROM edit_drafts
				WHERE edit_type = 'rename_speaker' AND status = 'pending_review'
			`)
			if err != nil {
				return fmt.Errorf("query pending rename drafts for updated speaker %s: %w", speakerID, err)
			}
			type draftUpdate struct {
				id          string
				payloadJSON string
				diffPreview string
			}
			var updates []draftUpdate
			for dRows.Next() {
				var id, payloadJSON, baseSnap string
				if err := dRows.Scan(&id, &payloadJSON, &baseSnap); err != nil {
					_ = dRows.Close()
					return err
				}
				var p voiceprint.RenameSpeakerDraftPayload
				if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
					continue
				}
				if strings.TrimSpace(p.SpeakerID) != speakerID {
					continue
				}
				p.DisplayName = nameToSave
				newPayloadBytes, err := json.Marshal(p)
				if err != nil {
					continue
				}
				var base renameSpeakerBase
				_ = json.Unmarshal([]byte(baseSnap), &base)
				fromLabel := cmp.Or(strings.TrimSpace(base.DisplayName), p.SpeakerLabel)
				updates = append(updates, draftUpdate{
					id:          id,
					payloadJSON: string(newPayloadBytes),
					diffPreview: fmt.Sprintf("%s: %s -> %s", p.SpeakerLabel, fromLabel, nameToSave),
				})
			}
			if err := dRows.Err(); err != nil {
				_ = dRows.Close()
				return err
			}
			if err := dRows.Close(); err != nil {
				return err
			}
			for _, u := range updates {
				if _, err := tx.ExecContext(ctx, `
					UPDATE edit_drafts SET payload_json = ?, diff_preview = ? WHERE id = ?
				`, u.payloadJSON, u.diffPreview, u.id); err != nil {
					return fmt.Errorf("refresh pending draft %s after speaker rename: %w", u.id, err)
				}
			}
		}
		return nil
	}); err != nil {
		return SpeakerDirectoryItem{}, err
	}

	items, err := s.ListSpeakers(ctx)
	if err != nil {
		return SpeakerDirectoryItem{}, err
	}
	for _, it := range items {
		if it.SpeakerID == speakerID {
			return it, nil
		}
	}
	return SpeakerDirectoryItem{}, fmt.Errorf("speaker %q: %w", speakerID, ErrNotFound)
}

func (s *Service) MergeSpeakers(ctx context.Context, targetSpeakerID, sourceSpeakerID string) (MergeSpeakersOutput, error) {
	targetSpeakerID = strings.TrimSpace(targetSpeakerID)
	sourceSpeakerID = strings.TrimSpace(sourceSpeakerID)
	if targetSpeakerID == "" || sourceSpeakerID == "" {
		return MergeSpeakersOutput{}, validationErrorf("target_speaker_id and source_speaker_id are required")
	}
	if targetSpeakerID == sourceSpeakerID {
		return MergeSpeakersOutput{}, validationErrorf("cannot merge a speaker into itself")
	}

	nowStr := db.FormatTimestamp(s.now())
	var out MergeSpeakersOutput

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			targetName   string
			targetIsSelf int
			sourceName   string
			sourceIsSelf int
		)
		if err := tx.QueryRowContext(ctx, `SELECT display_name, is_self FROM speakers WHERE id = ?`, targetSpeakerID).Scan(&targetName, &targetIsSelf); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("target speaker %q: %w", targetSpeakerID, ErrNotFound)
			}
			return fmt.Errorf("load target speaker %s: %w", targetSpeakerID, err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT display_name, is_self FROM speakers WHERE id = ?`, sourceSpeakerID).Scan(&sourceName, &sourceIsSelf); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("source speaker %q: %w", sourceSpeakerID, ErrNotFound)
			}
			return fmt.Errorf("load source speaker %s: %w", sourceSpeakerID, err)
		}
		if sourceIsSelf != 0 && targetIsSelf == 0 {
			return validationErrorf("cannot merge canonical self speaker into a non-self speaker")
		}

		type reboundSessSpk struct {
			sessionID    string
			speakerLabel string
		}
		var reboundList []reboundSessSpk
		rbRows, err := tx.QueryContext(ctx, `
			SELECT session_id, speaker_label
			FROM session_speakers
			WHERE speaker_id = ?
		`, sourceSpeakerID)
		if err != nil {
			return fmt.Errorf("query session_speakers to re-parent: %w", err)
		}
		for rbRows.Next() {
			var rb reboundSessSpk
			if err := rbRows.Scan(&rb.sessionID, &rb.speakerLabel); err != nil {
				_ = rbRows.Close()
				return err
			}
			reboundList = append(reboundList, rb)
		}
		if err := rbRows.Err(); err != nil {
			_ = rbRows.Close()
			return err
		}
		if err := rbRows.Close(); err != nil {
			return err
		}

		ssRes, err := tx.ExecContext(ctx, `
			UPDATE session_speakers
			SET speaker_id = ?, display_name = ?, updated_at = ?
			WHERE speaker_id = ?
		`, targetSpeakerID, targetName, nowStr, sourceSpeakerID)
		if err != nil {
			return fmt.Errorf("re-parent session_speakers: %w", err)
		}
		reboundSessions, _ := ssRes.RowsAffected()

		for _, rb := range reboundList {
			if sourceName != targetName {
				if err := db.RefreshSessionSemanticChunkSpeakerNameTx(ctx, tx, rb.sessionID, rb.speakerLabel, sourceName, targetName); err != nil {
					return err
				}
			}
			if err := cleanupPendingRenameDraftsForSpeakerTx(ctx, tx, rb.sessionID, rb.speakerLabel, ""); err != nil {
				return err
			}
		}
		if targetIsSelf != 0 && len(reboundList) > 0 {
			seenReboundSess := make(map[string]struct{}, len(reboundList))
			vpModelID := s.voiceprintModelID()
			for _, rb := range reboundList {
				if _, seen := seenReboundSess[rb.sessionID]; seen {
					continue
				}
				seenReboundSess[rb.sessionID] = struct{}{}
				if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, rb.sessionID, vpModelID, nowStr); err != nil {
					return err
				}
			}
		}

		modelRows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT model_id FROM speaker_embeddings WHERE speaker_id = ?
		`, sourceSpeakerID)
		if err != nil {
			return fmt.Errorf("query source speaker embedding models: %w", err)
		}
		var affectedModels []string
		for modelRows.Next() {
			var mid string
			if err := modelRows.Scan(&mid); err != nil {
				_ = modelRows.Close()
				return err
			}
			affectedModels = append(affectedModels, mid)
		}
		_ = modelRows.Close()

		embRes, err := tx.ExecContext(ctx, `
			UPDATE speaker_embeddings
			SET speaker_id = ?
			WHERE speaker_id = ?
		`, targetSpeakerID, sourceSpeakerID)
		if err != nil {
			return fmt.Errorf("re-parent speaker_embeddings: %w", err)
		}
		reboundEmbs, _ := embRes.RowsAffected()

		if _, err := tx.ExecContext(ctx, `DELETE FROM speakers WHERE id = ?`, sourceSpeakerID); err != nil {
			return fmt.Errorf("delete merged source speaker %s: %w", sourceSpeakerID, err)
		}

		draftRows, err := tx.QueryContext(ctx, `
			SELECT id, session_id, payload_json
			FROM edit_drafts
			WHERE edit_type = 'rename_speaker' AND status = 'pending_review'
		`)
		if err != nil {
			return fmt.Errorf("query pending rename drafts for merged speaker %s: %w", sourceSpeakerID, err)
		}
		var staleDraftIDs []string
		staleDraftSessions := make(map[string]bool)
		for draftRows.Next() {
			var draftID, draftSessionID, payloadJSON string
			if err := draftRows.Scan(&draftID, &draftSessionID, &payloadJSON); err != nil {
				_ = draftRows.Close()
				return fmt.Errorf("scan pending rename draft during merge: %w", err)
			}
			var p voiceprint.RenameSpeakerDraftPayload
			if err := json.Unmarshal([]byte(payloadJSON), &p); err == nil && strings.TrimSpace(p.SpeakerID) == sourceSpeakerID {
				staleDraftIDs = append(staleDraftIDs, draftID)
				staleDraftSessions[draftSessionID] = true
			}
		}
		if err := draftRows.Err(); err != nil {
			_ = draftRows.Close()
			return fmt.Errorf("iterate pending rename drafts during merge: %w", err)
		}
		if err := draftRows.Close(); err != nil {
			return fmt.Errorf("close pending rename drafts during merge: %w", err)
		}
		for _, did := range staleDraftIDs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, did); err != nil {
				return fmt.Errorf("delete stale draft %s after speaker merge: %w", did, err)
			}
		}

		vpSnap := s.voiceprintSnapshot()
		for _, mid := range affectedModels {
			if err := db.PruneSpeakerEmbeddingsTx(ctx, tx, targetSpeakerID, mid, vpSnap.maxSamplesPerSpeaker(), ""); err != nil {
				return err
			}
		}

		var retroCreated int
		if vpSnap.enabled && vpSnap.modelID != "" && reboundEmbs > 0 {
			retroCreated, err = voiceprint.RunRetroactiveMatchTx(ctx, tx, vpSnap.modelID, vpSnap.cfg.Thresholds, nowStr)
			if err != nil {
				return err
			}
		}
		for sid := range staleDraftSessions {
			if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sid, vpSnap.modelID, nowStr); err != nil {
				return err
			}
		}

		out = MergeSpeakersOutput{
			TargetSpeakerID:          targetSpeakerID,
			SourceSpeakerID:          sourceSpeakerID,
			DisplayName:              targetName,
			ReboundSessions:          int(reboundSessions),
			ReboundEmbeddings:        int(reboundEmbs),
			RetroactiveDraftsCreated: retroCreated,
		}
		return nil
	}); err != nil {
		return MergeSpeakersOutput{}, err
	}
	return out, nil
}

func (s *Service) ListSpeakerEmbeddings(ctx context.Context, speakerID string) ([]SpeakerEmbeddingItem, error) {
	speakerID = strings.TrimSpace(speakerID)
	if speakerID == "" {
		return nil, validationErrorf("speaker_id is required")
	}

	var exists int
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT 1 FROM speakers WHERE id = ?`, speakerID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("speaker %q: %w", speakerID, ErrNotFound)
		}
		return nil, fmt.Errorf("check speaker %s: %w", speakerID, err)
	}

	rows, err := s.store.Reader().QueryContext(ctx, `
		SELECT e.id, COALESCE(e.speaker_id, ''), COALESCE(e.session_id, ''), COALESCE(s.title, ''),
		       e.speaker_label, e.source_type, e.model_id, e.speech_ms, e.quality_score,
		       e.verified, e.sample_start_ms, e.sample_end_ms, e.created_at
		FROM speaker_embeddings e
		LEFT JOIN sessions s ON s.id = e.session_id
		WHERE e.speaker_id = ?
		ORDER BY e.verified DESC, e.quality_score DESC, e.created_at DESC
	`, speakerID)
	if err != nil {
		return nil, fmt.Errorf("list speaker embeddings: %w", err)
	}
	defer rows.Close()

	out := []SpeakerEmbeddingItem{}
	for rows.Next() {
		var (
			it          SpeakerEmbeddingItem
			verifiedInt int
		)
		if err := rows.Scan(
			&it.ID, &it.SpeakerID, &it.SessionID, &it.SessionTitle,
			&it.SpeakerLabel, &it.SourceType, &it.ModelID, &it.SpeechMs, &it.QualityScore,
			&verifiedInt, &it.SampleStartMs, &it.SampleEndMs, &it.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan speaker embedding: %w", err)
		}
		it.Verified = verifiedInt != 0
		out = append(out, it)
	}
	return out, rows.Err()
}

func (s *Service) DeleteVoiceprintEmbedding(ctx context.Context, embeddingID string) (DeleteEmbeddingOutput, error) {
	embeddingID = strings.TrimSpace(embeddingID)
	if embeddingID == "" {
		return DeleteEmbeddingOutput{}, validationErrorf("embedding_id is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var (
			sessionID    string
			speakerLabel string
			modelID      string
		)
		err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(session_id, ''), speaker_label, model_id
			FROM speaker_embeddings
			WHERE id = ?
		`, embeddingID).Scan(&sessionID, &speakerLabel, &modelID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("voiceprint embedding %q: %w", embeddingID, ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("lookup voiceprint embedding %s: %w", embeddingID, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM speaker_embeddings WHERE id = ?`, embeddingID); err != nil {
			return fmt.Errorf("delete voiceprint embedding %s: %w", embeddingID, err)
		}
		if _, err := db.RestoreFoldedMonoSessionsWithoutSelfGalleryTx(ctx, tx); err != nil {
			return err
		}
		if strings.TrimSpace(sessionID) == "" {
			return nil
		}
		return db.RecordVoiceprintRevocationTx(ctx, tx, sessionID, speakerLabel, modelID, nowStr)
	}); err != nil {
		return DeleteEmbeddingOutput{}, err
	}
	return DeleteEmbeddingOutput{
		EmbeddingID: embeddingID,
		Deleted:     true,
	}, nil
}

func (s *Service) GetVoiceprintStatus(ctx context.Context) (VoiceprintStatusOutput, error) {
	snap := s.voiceprintSnapshot()
	vp := snap.cfg
	vpModelID := snap.modelID
	vpEnabled := snap.enabled
	counts, err := s.store.CountVoiceprintStats(ctx, vpModelID)
	if err != nil {
		return VoiceprintStatusOutput{}, err
	}

	mode := cmp.Or(vp.Mode, "disabled")
	health := voiceprint.HealthStatus{
		OK:      false,
		Mode:    mode,
		ModelID: vpModelID,
		Message: "voiceprint disabled",
	}
	if vpEnabled {
		if vp.Extractor != nil {
			health = vp.Extractor.Health(ctx)
		} else {
			health.Message = "voiceprint extractor not initialized"
		}
	}

	return VoiceprintStatusOutput{
		Enabled:                 vpEnabled,
		Mode:                    mode,
		ModelID:                 vpModelID,
		Health:                  health,
		VerifiedEmbeddings:      counts.VerifiedEmbeddings,
		UnmatchedEmbeddings:     counts.UnmatchedEmbeddings,
		PendingBackfillSessions: counts.PendingBackfillSessions,
		ActiveJobs:              counts.ActiveJobs,
		FailedJobs:              counts.FailedJobs,
	}, nil
}

func (s *Service) TriggerVoiceprintBackfill(ctx context.Context, force bool) (VoiceprintBackfillOutput, error) {
	snap := s.voiceprintSnapshot()
	if !snap.enabled || snap.modelID == "" {
		return VoiceprintBackfillOutput{}, fmt.Errorf("voiceprint is disabled; enable voiceprint in config.yaml first: %w", ErrConflict)
	}

	vpModelID := snap.modelID
	nowStr := db.FormatTimestamp(s.now())
	var out VoiceprintBackfillOutput
	out.ModelID = vpModelID

	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		query := `
			SELECT s.id, COALESCE(s.primary_asset_id, ''), s.duplicate_of_session_id
			FROM sessions s
			WHERE s.status = 'done'
			  AND s.kind != ?
			  AND COALESCE(s.primary_asset_id, '') != ''
			  AND EXISTS (SELECT 1 FROM transcript_segments ts WHERE ts.session_id = s.id)
		`
		args := []any{db.SessionKindMediaOrNoise}
		if force {
			query += `
			  AND (
			      s.duplicate_of_session_id = ''
			      OR EXISTS (
			          SELECT 1 FROM sessions p
			          WHERE p.id = s.duplicate_of_session_id
			            AND p.status = 'done'
			            AND p.kind != ?
			      )
			  )
			`
			args = append(args, db.SessionKindMediaOrNoise)
		} else {
			query += `
			  AND NOT EXISTS (
			      SELECT 1 FROM voiceprint_attempts va
			      WHERE va.session_id = s.id AND va.model_id = ?
			  )
			  AND (
			      (
			          s.duplicate_of_session_id = ''
			          AND NOT EXISTS (
			              SELECT 1 FROM speaker_embeddings e
			              WHERE e.session_id = s.id AND e.model_id = ?
			          )
			          AND EXISTS (
			              SELECT 1 FROM transcript_segments ts
			              WHERE ts.session_id = s.id
			                AND ts.speaker_label != ''
			                AND NOT EXISTS (
			                    SELECT 1 FROM voiceprint_revocations r
			                    WHERE r.session_id = s.id
			                      AND r.speaker_label = ts.speaker_label
			                      AND r.model_id = ?
			                )
			          )
			      )
			      OR (
			          s.duplicate_of_session_id != ''
			          AND EXISTS (
			              SELECT 1 FROM sessions p
			              WHERE p.id = s.duplicate_of_session_id
			                AND p.status = 'done'
			                AND p.kind != ?
			          )
			          AND NOT EXISTS (
			              SELECT 1 FROM voiceprint_revocations r
			              WHERE r.session_id = s.id AND r.model_id = ?
			          )
			          AND NOT EXISTS (
			              SELECT 1 FROM speaker_embeddings e
			              JOIN speakers spk ON spk.id = e.speaker_id
			              WHERE e.session_id = s.id
			                AND e.model_id = ?
			                AND e.verified = 1
			                AND spk.is_self = 1
			          )
			      )
			  )
			`
			args = append(args, vpModelID, vpModelID, vpModelID, db.SessionKindMediaOrNoise, vpModelID, vpModelID)
		}
		query += ` ORDER BY unixepoch(s.started_at, 'subsec') DESC, s.id DESC`

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("query sessions for voiceprint backfill: %w", err)
		}
		type target struct {
			sessionID   string
			assetID     string
			duplicateOf string
		}
		var targets []target
		for rows.Next() {
			var t target
			if err := rows.Scan(&t.sessionID, &t.assetID, &t.duplicateOf); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan backfill session: %w", err)
			}
			targets = append(targets, t)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}

		for _, t := range targets {
			stage := "backfill"
			if t.duplicateOf != "" {
				stage = "cold_start_self"
			}
			_, created, err := db.EnqueueVoiceprintJobTx(ctx, tx, t.sessionID, t.assetID, stage, nowStr)
			if err != nil {
				return err
			}
			if created {
				out.EnqueuedCount++
			} else {
				out.SkippedCount++
			}
		}
		return nil
	}); err != nil {
		return VoiceprintBackfillOutput{}, err
	}
	return out, nil
}

func (s *Service) BatchReviewDrafts(ctx context.Context, in BatchReviewDraftsInput) (BatchReviewDraftsOutput, error) {
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action != "approve" && action != "reject" {
		return BatchReviewDraftsOutput{}, validationErrorf("action must be approve or reject")
	}
	uniqueIDs := make([]string, 0, len(in.DraftIDs))
	for _, raw := range in.DraftIDs {
		id := strings.TrimSpace(raw)
		if id != "" && !slices.Contains(uniqueIDs, id) {
			uniqueIDs = append(uniqueIDs, id)
		}
	}
	if len(uniqueIDs) == 0 {
		return BatchReviewDraftsOutput{}, validationErrorf("draft_ids must contain at least one draft ID")
	}
	if len(uniqueIDs) > MaxDraftsLimit {
		return BatchReviewDraftsOutput{}, validationErrorf("draft_ids exceeds maximum batch size of %d", MaxDraftsLimit)
	}

	out := BatchReviewDraftsOutput{
		Action: action,
		Drafts: make([]EditDraftItem, 0, len(uniqueIDs)),
	}
	for _, id := range uniqueIDs {
		var (
			item EditDraftItem
			err  error
		)
		if action == "approve" {
			item, err = s.ApproveDraft(ctx, id)
		} else {
			item, err = s.RejectDraft(ctx, id)
		}
		if err != nil {
			out.Failed = append(out.Failed, BatchReviewFailure{
				DraftID: id,
				Error:   err.Error(),
			})
			continue
		}
		out.Processed++
		out.Drafts = append(out.Drafts, item)
		out.RetroactiveDraftsCreated += item.RetroactiveDraftsCreated
	}
	return out, nil
}

const (
	maxDraftAudioPreviewMs   int64 = 5000
	maxSessionAudioPreviewMs int64 = 10000
)

type DraftAudioPreviewPlan struct {
	DraftID       string
	Session       db.Session
	Assets        []db.AudioAsset
	SpeakerLabel  string
	Channel       string
	SampleStartMs int64
	SampleEndMs   int64
}

// ResolveDraftAudioPreview resolves the representative 3~5s audio span for a rename_speaker draft,
// using payload sample_start_ms/sample_end_ms first, falling back to speaker_embeddings and
// clean transcript spans if absent, and clamping duration to at most 5 seconds.
func (s *Service) ResolveDraftAudioPreview(ctx context.Context, draftID string) (DraftAudioPreviewPlan, error) {
	draftID = strings.TrimSpace(draftID)
	if draftID == "" {
		return DraftAudioPreviewPlan{}, validationErrorf("draft_id is required")
	}

	var (
		sessionID   string
		editType    string
		payloadJSON string
	)
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT session_id, edit_type, payload_json
		FROM edit_drafts
		WHERE id = ?
	`, draftID).Scan(&sessionID, &editType, &payloadJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftAudioPreviewPlan{}, fmt.Errorf("draft %q: %w", draftID, ErrNotFound)
	}
	if err != nil {
		return DraftAudioPreviewPlan{}, fmt.Errorf("load draft %q for audio preview: %w", draftID, err)
	}
	if editType != "rename_speaker" {
		return DraftAudioPreviewPlan{}, validationErrorf("audio preview is only supported for rename_speaker drafts")
	}

	var payload voiceprint.RenameSpeakerDraftPayload
	if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
		return DraftAudioPreviewPlan{}, fmt.Errorf("decode rename_speaker payload: %w", err)
	}
	speakerLabel := strings.TrimSpace(payload.SpeakerLabel)
	if speakerLabel == "" {
		return DraftAudioPreviewPlan{}, validationErrorf("rename_speaker draft missing speaker_label")
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DraftAudioPreviewPlan{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return DraftAudioPreviewPlan{}, fmt.Errorf("load session %q for audio preview: %w", sessionID, err)
	}
	assets, err := s.store.ListSessionAudioAssets(ctx, sessionID)
	if err != nil {
		return DraftAudioPreviewPlan{}, fmt.Errorf("list assets for audio preview %q: %w", sessionID, err)
	}
	if len(assets) == 0 {
		return DraftAudioPreviewPlan{}, fmt.Errorf("audio assets for session %q: %w", sessionID, ErrNotFound)
	}

	startMs := payload.SampleStartMs
	endMs := payload.SampleEndMs

	if endMs <= startMs {
		var embStart, embEnd int64
		if err := s.store.Reader().QueryRowContext(ctx, `
			SELECT sample_start_ms, sample_end_ms
			FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ? AND sample_end_ms > sample_start_ms
			ORDER BY created_at DESC, id DESC
			LIMIT 1
		`, sessionID, speakerLabel).Scan(&embStart, &embEnd); err == nil && embEnd > embStart {
			startMs = embStart
			endMs = embEnd
		}
	}

	var channel string
	segs, segErr := s.store.ListTranscriptSegments(ctx, sessionID)
	if segErr == nil && len(segs) > 0 {
		for _, seg := range segs {
			if strings.TrimSpace(seg.SpeakerLabel) == speakerLabel && seg.Channel != "" {
				channel = seg.Channel
				break
			}
		}
		if endMs <= startMs {
			if sels := voiceprint.SelectCleanSpans(segs, []string{speakerLabel}); sels != nil {
				if sel, ok := sels[speakerLabel]; ok && sel.SampleEndMs > sel.SampleStartMs {
					startMs = sel.SampleStartMs
					endMs = sel.SampleEndMs
				}
			}
		}
		if endMs <= startMs {
			for _, seg := range segs {
				if strings.TrimSpace(seg.SpeakerLabel) == speakerLabel && (seg.EndMs-seg.StartMs) > (endMs-startMs) {
					startMs = max(int64(0), seg.StartMs)
					endMs = seg.EndMs
				}
			}
		}
	}

	if endMs <= startMs {
		return DraftAudioPreviewPlan{}, fmt.Errorf("no representative audio span available for draft %q: %w", draftID, ErrNotFound)
	}
	if endMs-startMs > maxDraftAudioPreviewMs {
		endMs = startMs + maxDraftAudioPreviewMs
	}

	return DraftAudioPreviewPlan{
		DraftID:       draftID,
		Session:       sess,
		Assets:        assets,
		SpeakerLabel:  speakerLabel,
		Channel:       channel,
		SampleStartMs: startMs,
		SampleEndMs:   endMs,
	}, nil
}

// ResolveSessionAudioPreview resolves a bounded representative audio clip (<= 10s)
// for a session's inline preview (unnamed voiceprint clusters, speaker samples, or
// speaker preview buttons), automatically honoring logical episode offsets and
// dual-track channel separation when speakerLabel is supplied.
func (s *Service) ResolveSessionAudioPreview(ctx context.Context, sessionID, speakerLabel string, startMs, endMs int64) (DraftAudioPreviewPlan, error) {
	sessionID = strings.TrimSpace(sessionID)
	speakerLabel = strings.TrimSpace(speakerLabel)
	if sessionID == "" {
		return DraftAudioPreviewPlan{}, validationErrorf("session_id is required")
	}
	if startMs < 0 {
		return DraftAudioPreviewPlan{}, validationErrorf("start_ms must be >= 0")
	}
	if endMs <= startMs {
		return DraftAudioPreviewPlan{}, validationErrorf("end_ms must be greater than start_ms")
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DraftAudioPreviewPlan{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return DraftAudioPreviewPlan{}, fmt.Errorf("load session %q for audio preview: %w", sessionID, err)
	}
	assets, err := s.store.ListSessionAudioAssets(ctx, sessionID)
	if err != nil {
		return DraftAudioPreviewPlan{}, fmt.Errorf("list assets for session audio preview %q: %w", sessionID, err)
	}
	if len(assets) == 0 {
		return DraftAudioPreviewPlan{}, fmt.Errorf("audio assets for session %q: %w", sessionID, ErrNotFound)
	}

	var channel string
	if speakerLabel != "" {
		if segs, segErr := s.store.ListTranscriptSegments(ctx, sessionID); segErr == nil {
			for _, seg := range segs {
				if strings.TrimSpace(seg.SpeakerLabel) == speakerLabel && seg.Channel != "" {
					channel = seg.Channel
					break
				}
			}
		}
	}

	if endMs-startMs > maxSessionAudioPreviewMs {
		endMs = startMs + maxSessionAudioPreviewMs
	}

	return DraftAudioPreviewPlan{
		Session:       sess,
		Assets:        assets,
		SpeakerLabel:  speakerLabel,
		Channel:       channel,
		SampleStartMs: startMs,
		SampleEndMs:   endMs,
	}, nil
}
