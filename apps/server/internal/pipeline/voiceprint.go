package pipeline

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/dedup"
	"github.com/tiaot33/heard/apps/server/internal/stats"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

const (
	coldStartMinMatchedChars = 20
	coldStartMinMatchRatio   = 0.70
	coldStartMinRatioMargin  = 0.25
	defaultPreMatchTimeout   = 5 * time.Second
	coldStartOverlapMargin   = 5 * time.Minute
)

type VoiceprintConfig struct {
	Enabled              bool
	ModelID              string
	ModelIDFunc          func() string
	Ready                func() bool
	Extractor            voiceprint.Extractor
	Thresholds           voiceprint.MatchThresholds
	MaxSamplesPerSpeaker int
	Timeout              time.Duration
	PreMatchTimeout      time.Duration
}

func normalizeVoiceprintConfig(cfg VoiceprintConfig) VoiceprintConfig {
	cfg.ModelID = strings.TrimSpace(cfg.ModelID)
	if cfg.MaxSamplesPerSpeaker <= 0 {
		cfg.MaxSamplesPerSpeaker = voiceprint.DefaultMaxPerSpk
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 2 * time.Minute
	}
	if cfg.PreMatchTimeout <= 0 {
		cfg.PreMatchTimeout = defaultPreMatchTimeout
	}
	return cfg
}

func (rt *workerRuntime) effectiveVoiceprintModelID() string {
	if rt == nil {
		return ""
	}
	if id := strings.TrimSpace(rt.voiceprint.ModelID); id != "" {
		return id
	}
	if rt.voiceprint.ModelIDFunc != nil {
		return strings.TrimSpace(rt.voiceprint.ModelIDFunc())
	}
	return ""
}

func (rt *workerRuntime) voiceprintEnabled() bool {
	if rt == nil {
		return false
	}
	return rt.voiceprint.Enabled && rt.voiceprint.Extractor != nil && rt.effectiveVoiceprintModelID() != ""
}

func (rt *workerRuntime) voiceprintReady() bool {
	if !rt.voiceprintEnabled() {
		return false
	}
	if rt.voiceprint.Ready != nil && !rt.voiceprint.Ready() {
		return false
	}
	return true
}

func (w *Worker) effectiveVoiceprintModelID() string {
	return w.runtime.Load().effectiveVoiceprintModelID()
}

type preMatchResult struct {
	displayNames map[string]string
	hasSelf      bool
}

// runPreSummarizeVoiceprintMatch performs a lightweight, read-only voiceprint match
// before chunking and summarizing, guarded by a short non-blocking timeout so
// extraction errors or stalls never block or fail the core pipeline.
func (w *Worker) runPreSummarizeVoiceprintMatch(
	ctx context.Context,
	sess db.Session,
	assets []db.AudioAsset,
	segments []db.TranscriptSegment,
) preMatchResult {
	return w.runPreSummarizeVoiceprintMatchWithRuntime(ctx, w.runtime.Load(), sess, assets, segments)
}

func (w *Worker) runPreSummarizeVoiceprintMatchWithRuntime(
	ctx context.Context,
	rt *workerRuntime,
	sess db.Session,
	assets []db.AudioAsset,
	segments []db.TranscriptSegment,
) preMatchResult {
	out := preMatchResult{
		displayNames: make(map[string]string),
	}

	dismissedLabels := make(map[string]bool)
	if existingSpeakers, err := loadSessionSpeakerState(ctx, w.store.Reader(), sess.ID); err == nil {
		for lbl, st := range existingSpeakers {
			if st.resolutionSource == "dismissed" {
				dismissedLabels[lbl] = true
				continue
			}
			if st.displayName != "" {
				out.displayNames[lbl] = st.displayName
			}
			if st.isSelf && lbl != stats.SelfSpeakerLabel {
				out.hasSelf = true
			}
		}
	}

	if rt == nil {
		rt = w.runtime.Load()
	}
	vpCfg := rt.voiceprint
	vpModelID := rt.effectiveVoiceprintModelID()
	if !rt.voiceprintReady() || vpModelID == "" || len(segments) == 0 || len(assets) == 0 {
		return out
	}

	preCtx, cancel := context.WithTimeout(ctx, vpCfg.PreMatchTimeout)
	defer cancel()

	verifiedRows, err := w.store.ListVerifiedEmbeddings(preCtx, vpModelID)
	if err != nil || len(verifiedRows) == 0 {
		return out
	}

	gallery := make([]voiceprint.GallerySample, 0, len(verifiedRows))
	for _, row := range verifiedRows {
		if row.SessionID == sess.ID {
			continue
		}
		vec, decErr := voiceprint.DecodeVectorBlob(row.VectorBlob, row.Dim)
		if decErr != nil {
			continue
		}
		gallery = append(gallery, voiceprint.GallerySample{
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
		return out
	}

	var targetLabels []string
	seenLabel := make(map[string]bool)
	for _, seg := range segments {
		lbl := strings.TrimSpace(seg.SpeakerLabel)
		if lbl == "" || lbl == stats.SelfSpeakerLabel || seenLabel[lbl] || dismissedLabels[lbl] {
			continue
		}
		seenLabel[lbl] = true
		if out.displayNames[lbl] != "" {
			continue
		}
		targetLabels = append(targetLabels, lbl)
	}
	if len(targetLabels) == 0 {
		return out
	}

	selfSpeakerID, selfDisplayName := loadSelfSpeakerInfo(preCtx, w.store.Reader())
	draftCtx, draftErr := loadRenameDraftContext(preCtx, w.store.Reader(), sess.ID, selfSpeakerID, selfDisplayName)
	if draftErr != nil {
		w.logger.Warn("load rename draft context for pre-summarize voiceprint failed",
			"session_id", sess.ID,
			"err", draftErr,
		)
	}

	isDual := hasPrimaryDualTrackAsset(assets)

	sliceSegments := segments
	if withWords, loadErr := w.store.ListTranscriptSegmentsWithWords(preCtx, sess.ID); loadErr == nil && len(withWords) > 0 {
		sliceSegments = withWords
	}

	type extractOutcome struct {
		prepByLabel map[string]voiceprint.PreparedSlice
		resp        voiceprint.ExtractResponse
		err         error
	}
	resCh := make(chan extractOutcome, 1)
	go func() {
		tmpDir, mkErr := os.MkdirTemp("", "heard-vp-pre-*")
		if mkErr != nil {
			resCh <- extractOutcome{err: mkErr}
			return
		}
		defer os.RemoveAll(tmpDir)

		prepared, sliceErr := voiceprint.ExtractSpeakerSlices(
			preCtx, w.ffmpegBin, w.dataDir, sess, assets, sliceSegments, targetLabels, tmpDir,
		)
		if sliceErr != nil || len(prepared) == 0 {
			resCh <- extractOutcome{err: sliceErr}
			return
		}
		sliceInputs := make([]voiceprint.SliceInput, len(prepared))
		prepByLabel := make(map[string]voiceprint.PreparedSlice, len(prepared))
		for i, p := range prepared {
			sliceInputs[i] = voiceprint.SliceInput{
				SpeakerLabel: p.SpeakerLabel,
				AudioPath:    p.AudioPath,
				SourceType:   p.SourceType,
			}
			prepByLabel[p.SpeakerLabel] = p
		}
		resp, extErr := vpCfg.Extractor.Extract(preCtx, sliceInputs)
		if extErr != nil {
			resCh <- extractOutcome{err: extErr}
			return
		}
		if valErr := validateExtractResponse(resp, vpModelID, prepByLabel); valErr != nil {
			resCh <- extractOutcome{err: valErr}
			return
		}
		resCh <- extractOutcome{prepByLabel: prepByLabel, resp: resp}
	}()

	var outcome extractOutcome
	select {
	case outcome = <-resCh:
		if outcome.err != nil {
			w.logger.Warn("pre-summarize voiceprint match degraded gracefully",
				"session_id", sess.ID,
				"err", outcome.err,
			)
			return out
		}
	case <-preCtx.Done():
		w.logger.Warn("pre-summarize voiceprint match timed out; continuing without pre-match",
			"session_id", sess.ID,
			"timeout", vpCfg.PreMatchTimeout.String(),
		)
		return out
	}

	th := vpCfg.Thresholds
	th.AutoBindSelf = th.AutoBindSelf && !isDual
	for _, r := range outcome.resp.Results {
		if r.Status != voiceprint.StatusOK || r.SpeechMs < voiceprint.MinEnrollableMs || len(r.Vector) == 0 {
			continue
		}
		prep, ok := outcome.prepByLabel[r.SpeakerLabel]
		if !ok {
			continue
		}
		effGallery := gallery
		if isDual && !prep.IsLeftTrack {
			effGallery = voiceprint.FilterGalleryExcludeSelf(gallery)
		}
		if len(effGallery) == 0 {
			continue
		}
		if dismissedLabels[r.SpeakerLabel] {
			continue
		}
		decision := voiceprint.EvaluateMatch(r.Vector, sess.SourceType, r.SpeechMs, effGallery, nil, th)
		if !decision.HighConfidence || decision.Best == nil {
			continue
		}
		if draftErr == nil && draftCtx.isRejectedCandidate(r.SpeakerLabel, *decision.Best) {
			continue
		}
		name := strings.TrimSpace(decision.Best.DisplayName)
		if decision.Best.IsSelf && !isDual {
			out.hasSelf = true
			if name == "" {
				name = stats.SelfDisplayName
			}
		}
		if name != "" {
			out.displayNames[r.SpeakerLabel] = name
		}
	}
	return out
}

func (w *Worker) voiceprintEnabled() bool {
	return w.runtime.Load().voiceprintEnabled()
}

func (w *Worker) voiceprintReady() bool {
	return w.runtime.Load().voiceprintReady()
}

func (w *Worker) enqueuePostCompleteVoiceprintJobs(ctx context.Context, sessionID string) {
	if !w.voiceprintEnabled() {
		return
	}
	sess, err := w.store.GetSession(ctx, sessionID)
	if err != nil {
		w.logger.Warn("load completed session for voiceprint enqueue failed", "session_id", sessionID, "err", err)
		return
	}
	if sess.Status != "done" || sess.Kind == db.SessionKindMediaOrNoise {
		return
	}
	stage := "queued"
	if sess.DuplicateOfSessionID != "" {
		stage = "cold_start_self"
	}
	if _, _, err := w.store.EnqueueVoiceprintJob(ctx, sess.ID, sess.PrimaryAssetID, stage, w.now()); err != nil {
		w.logger.Warn("enqueue voiceprint job failed", "session_id", sess.ID, "err", err)
	}

	if sess.DuplicateOfSessionID == "" {
		w.enqueueFoldedDuplicateColdStartJobs(ctx, sess)
	}
}

func (w *Worker) enqueueFoldedDuplicateColdStartJobs(ctx context.Context, primarySess db.Session) {
	vpModelID := w.effectiveVoiceprintModelID()
	assets, err := w.store.ListSessionAudioAssets(ctx, primarySess.ID)
	if err != nil || !hasPrimaryDualTrackAsset(assets) {
		return
	}

	type coldStartTarget struct {
		sessionID string
		assetID   string
		stage     string
	}
	seen := make(map[string]bool)
	var targets []coldStartTarget

	// 1. Folded duplicates linked directly to this dual-track primary session.
	rows, err := w.store.Reader().QueryContext(ctx, `
		SELECT s.id, COALESCE(s.primary_asset_id, '')
		FROM sessions s
		WHERE s.duplicate_of_session_id = ?
		  AND s.status = 'done'
		  AND s.kind != ?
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
	`, primarySess.ID, db.SessionKindMediaOrNoise, vpModelID, vpModelID)
	if err != nil {
		w.logger.Warn("query folded duplicates for cold-start voiceprint failed", "primary_session_id", primarySess.ID, "err", err)
	} else {
		for rows.Next() {
			var sid, aid string
			if scanErr := rows.Scan(&sid, &aid); scanErr == nil && !seen[sid] {
				seen[sid] = true
				targets = append(targets, coldStartTarget{sessionID: sid, assetID: aid, stage: "cold_start_self"})
			}
		}
		_ = rows.Close()
	}

	// 2. Partial-overlap external (non-dual, non-folded) sessions that completed before this dual-track session.
	if st, ok := parseRFC3339UTC(primarySess.StartedAt); ok {
		et, etOK := parseRFC3339UTC(primarySess.EndedAt)
		if !etOK || et.Before(st) {
			if primarySess.DurationMs > 0 {
				et = st.Add(time.Duration(primarySess.DurationMs) * time.Millisecond)
			} else {
				et = st
			}
		}
		winStart := db.FormatTimestamp(st.Add(-coldStartOverlapMargin))
		winEnd := db.FormatTimestamp(et.Add(coldStartOverlapMargin))

		ovRows, ovErr := w.store.Reader().QueryContext(ctx, `
			SELECT s.id, COALESCE(s.primary_asset_id, '')
			FROM sessions s
			WHERE s.id != ?
			  AND s.duplicate_of_session_id = ''
			  AND s.status = 'done'
			  AND s.timestamp_trusted = 1
			  AND s.kind != ?
			  AND NOT EXISTS (
			      SELECT 1 FROM audio_assets a
			      WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
			  )
			  AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
			  AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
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
		`, primarySess.ID, db.SessionKindMediaOrNoise, winStart, winEnd, vpModelID, vpModelID)
		if ovErr != nil {
			w.logger.Warn("query partial-overlap external sessions for cold-start voiceprint failed", "primary_session_id", primarySess.ID, "err", ovErr)
		} else {
			for ovRows.Next() {
				var sid, aid string
				if scanErr := ovRows.Scan(&sid, &aid); scanErr == nil && !seen[sid] {
					seen[sid] = true
					targets = append(targets, coldStartTarget{sessionID: sid, assetID: aid, stage: "queued"})
				}
			}
			_ = ovRows.Close()
		}
	}

	for _, t := range targets {
		if _, _, err := w.store.EnqueueVoiceprintJob(ctx, t.sessionID, t.assetID, t.stage, w.now()); err != nil {
			w.logger.Warn("enqueue cold-start voiceprint job failed", "session_id", t.sessionID, "stage", t.stage, "err", err)
		}
	}
}

func (w *Worker) runVoiceprintJob(ctx context.Context, rt *workerRuntime, job db.Job) error {
	if rt == nil {
		rt = w.runtime.Load()
	}
	vpModelID := rt.effectiveVoiceprintModelID()
	if !rt.voiceprint.Enabled || rt.voiceprint.Extractor == nil || vpModelID == "" {
		return permanentErrorf("voiceprint extractor is disabled or not configured")
	}

	sess, err := w.store.GetSession(ctx, job.SessionID)
	if err != nil {
		return permanentErrorf("load session %s for voiceprint: %w", job.SessionID, err)
	}
	if sess.Status != "done" || sess.Kind == db.SessionKindMediaOrNoise {
		return w.store.CompleteVoiceprintJob(ctx, job.ID, job.LeaseToken, "skipped_noise", w.now())
	}

	assets, err := w.store.ListSessionAudioAssets(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list session assets for voiceprint %s: %w", sess.ID, err)
	}
	segments, err := w.store.ListTranscriptSegmentsWithWords(ctx, sess.ID)
	if err != nil {
		return fmt.Errorf("list transcript segments for voiceprint %s: %w", sess.ID, err)
	}
	transcriptHash := db.ComputeVoiceprintTranscriptHashFromSegments(segments)
	if len(segments) == 0 || len(assets) == 0 {
		return w.store.CommitVoiceprintJobWithSnapshot(ctx, job.ID, job.LeaseToken, transcriptHash, w.now(), func(tx *sql.Tx, curSess db.Session, nowStr string) (string, string, error) {
			if err := db.RecordVoiceprintAttemptTx(ctx, tx, curSess.ID, vpModelID, "done_empty", nowStr); err != nil {
				return "", "", err
			}
			return "done_empty", "", nil
		})
	}

	tmpDir, err := os.MkdirTemp("", "heard-vp-*")
	if err != nil {
		return fmt.Errorf("create voiceprint temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	if sess.DuplicateOfSessionID != "" {
		return w.runFoldedDuplicateColdStart(ctx, rt, vpModelID, job, sess, assets, segments, transcriptHash, tmpDir)
	}

	return w.runNormalSessionVoiceprint(ctx, rt, vpModelID, job, sess, assets, segments, transcriptHash, tmpDir)
}

func (w *Worker) runFoldedDuplicateColdStart(
	ctx context.Context,
	rt *workerRuntime,
	vpModelID string,
	job db.Job,
	sess db.Session,
	assets []db.AudioAsset,
	segments []db.TranscriptSegment,
	transcriptHash string,
	tmpDir string,
) error {
	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "cold_start_self", w.now()); err != nil {
		return err
	}

	extIn, dualIns, err := w.store.LoadDedupAnalysisInputs(ctx, sess.ID, sess.DuplicateOfSessionID)
	if err != nil {
		return fmt.Errorf("load dedup inputs for cold start %s: %w", sess.ID, err)
	}
	if len(dualIns) == 0 || len(extIn.Segments) == 0 {
		return w.settleColdStartSkipped(ctx, vpModelID, job, transcriptHash, "skipped_duplicate")
	}

	analysis := dedup.Analyze(extIn, dualIns, dedup.DefaultOptions())
	selfMatch, ok := selectStrongSelfSpeakerMatch(analysis.SelfSpeakerMatches)
	if !ok {
		return w.settleColdStartSkipped(ctx, vpModelID, job, transcriptHash, "skipped_duplicate")
	}

	preSpeakers, err := loadSessionSpeakerState(ctx, w.store.Reader(), sess.ID)
	if err != nil {
		return fmt.Errorf("load pre-slice speaker state for %s: %w", sess.ID, err)
	}
	preSelfSpeakerID, preSelfDisplayName := loadSelfSpeakerInfo(ctx, w.store.Reader())
	preDraftCtx, err := loadRenameDraftContext(ctx, w.store.Reader(), sess.ID, preSelfSpeakerID, preSelfDisplayName)
	if err != nil {
		return fmt.Errorf("load pre-slice rename draft context for %s: %w", sess.ID, err)
	}
	if cur, exists := preSpeakers[selfMatch.SpeakerLabel]; (exists && ((cur.confirmedAt != "" && cur.speakerID != "" && !cur.isSelf) || cur.resolutionSource == "dismissed")) || preDraftCtx.rejectedSelf[selfMatch.SpeakerLabel] {
		return w.settleColdStartSkipped(ctx, vpModelID, job, transcriptHash, "done")
	}

	alignedSlice, slicedOK, err := voiceprint.ExtractAlignedSpeakerSlice(
		ctx, w.ffmpegBin, w.dataDir, sess, assets, segments, selfMatch.SpeakerLabel, selfMatch.AlignedSegments, tmpDir,
	)
	if err != nil {
		return fmt.Errorf("slice cold-start aligned speaker %s: %w", selfMatch.SpeakerLabel, err)
	}
	if !slicedOK {
		return w.settleColdStartSkipped(ctx, vpModelID, job, transcriptHash, "done_empty")
	}

	vpCfg := rt.voiceprint
	extractCtx, cancel := context.WithTimeout(ctx, vpCfg.Timeout)
	defer cancel()

	resp, err := vpCfg.Extractor.Extract(extractCtx, []voiceprint.SliceInput{{
		SpeakerLabel: alignedSlice.SpeakerLabel,
		AudioPath:    alignedSlice.AudioPath,
		SourceType:   alignedSlice.SourceType,
	}})
	if err != nil {
		return fmt.Errorf("extract cold-start self embedding for %s: %w", sess.ID, err)
	}
	prepByLabel := map[string]voiceprint.PreparedSlice{
		alignedSlice.SpeakerLabel: alignedSlice,
	}
	if err := validateExtractResponse(resp, vpModelID, prepByLabel); err != nil {
		return fmt.Errorf("invalid cold-start extractor response for %s: %w", sess.ID, err)
	}

	effModelID := cmp.Or(strings.TrimSpace(resp.ModelID), vpModelID)

	return w.store.CommitVoiceprintJobWithSnapshot(ctx, job.ID, job.LeaseToken, transcriptHash, w.now(), func(tx *sql.Tx, curSess db.Session, nowStr string) (string, string, error) {
		if curSess.Status != "done" || curSess.Kind == db.SessionKindMediaOrNoise {
			return "skipped_noise", "", nil
		}
		if curSess.DuplicateOfSessionID == "" {
			return "stale_unfolded", "queued", nil
		}

		existingSpeakers, err := loadSessionSpeakerState(ctx, tx, curSess.ID)
		if err != nil {
			return "", "", err
		}
		selfSpeakerID, selfDisplayName := loadSelfSpeakerInfo(ctx, tx)
		draftCtx, err := loadRenameDraftContext(ctx, tx, curSess.ID, selfSpeakerID, selfDisplayName)
		if err != nil {
			return "", "", err
		}
		if curSpk, exists := existingSpeakers[selfMatch.SpeakerLabel]; (exists && ((curSpk.confirmedAt != "" && curSpk.speakerID != "" && !curSpk.isSelf) || curSpk.resolutionSource == "dismissed")) || draftCtx.rejectedSelf[selfMatch.SpeakerLabel] {
			if err := db.RecordVoiceprintAttemptTx(ctx, tx, curSess.ID, effModelID, "done", nowStr); err != nil {
				return "", "", err
			}
			return "done", "", nil
		}

		newVerified := false
		for _, res := range resp.Results {
			if res.SpeakerLabel != selfMatch.SpeakerLabel || res.Status != voiceprint.StatusOK || res.SpeechMs < voiceprint.MinUsableSpeechMs || len(res.Vector) == 0 {
				continue
			}
			blob := voiceprint.EncodeVectorBlob(res.Vector)
			if len(blob) == 0 {
				continue
			}
			dim := resp.Dim
			if dim <= 0 {
				dim = len(res.Vector)
			}
			revoked, err := db.IsVoiceprintRevokedTx(ctx, tx, curSess.ID, res.SpeakerLabel, effModelID)
			if err != nil {
				return "", "", err
			}
			if revoked {
				continue
			}
			alreadyVerified, err := db.HasVerifiedEmbeddingTx(ctx, tx, curSess.ID, res.SpeakerLabel, effModelID)
			if err != nil {
				return "", "", err
			}
			selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, nowStr)
			if err != nil {
				return "", "", err
			}
			if !alreadyVerified {
				if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
					SessionID:     curSess.ID,
					SpeakerID:     selfSpk.ID,
					SpeakerLabel:  res.SpeakerLabel,
					SourceType:    curSess.SourceType,
					ModelID:       effModelID,
					Dim:           dim,
					VectorBlob:    blob,
					SpeechMs:      res.SpeechMs,
					QualityScore:  res.QualityScore,
					Verified:      true,
					SampleStartMs: alignedSlice.SampleStartMs,
					SampleEndMs:   alignedSlice.SampleEndMs,
					CreatedAt:     nowStr,
				}, vpCfg.MaxSamplesPerSpeaker); err != nil {
					return "", "", err
				}
				newVerified = true
			}
			// Always bind session_speakers when enrolling verified=1 on a folded duplicate
			// so unfolding later preserves the confirmed self binding rather than self-matching at 1.0.
			curSpk := existingSpeakers[res.SpeakerLabel]
			if curSpk.confirmedAt == "" {
				if err := upsertSessionSpeakerBindingTx(ctx, tx, curSess.ID, res.SpeakerLabel, selfSpk.ID, selfSpk.DisplayName, "hybrid", 1.0, nowStr, nowStr); err != nil {
					return "", "", err
				}
				if err := deletePendingSystemRenameDraftsTx(ctx, tx, curSess.ID, res.SpeakerLabel, false); err != nil {
					return "", "", err
				}
			}
		}

		if err := db.RecordVoiceprintAttemptTx(ctx, tx, curSess.ID, effModelID, "done", nowStr); err != nil {
			return "", "", err
		}
		if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, curSess.ID, effModelID, nowStr); err != nil {
			return "", "", err
		}
		if newVerified {
			if _, err := voiceprint.RunRetroactiveMatchTx(ctx, tx, effModelID, vpCfg.Thresholds, nowStr); err != nil {
				return "", "", err
			}
		}
		return "done", "", nil
	})
}

func (w *Worker) settleColdStartSkipped(ctx context.Context, vpModelID string, job db.Job, transcriptHash, stage string) error {
	return w.store.CommitVoiceprintJobWithSnapshot(ctx, job.ID, job.LeaseToken, transcriptHash, w.now(), func(tx *sql.Tx, curSess db.Session, nowStr string) (string, string, error) {
		if curSess.Status != "done" || curSess.Kind == db.SessionKindMediaOrNoise {
			return "skipped_noise", "", nil
		}
		if curSess.DuplicateOfSessionID == "" {
			return "stale_unfolded", "queued", nil
		}
		if err := db.RecordVoiceprintAttemptTx(ctx, tx, curSess.ID, vpModelID, stage, nowStr); err != nil {
			return "", "", err
		}
		return stage, "", nil
	})
}

func (w *Worker) runNormalSessionVoiceprint(
	ctx context.Context,
	rt *workerRuntime,
	vpModelID string,
	job db.Job,
	sess db.Session,
	assets []db.AudioAsset,
	segments []db.TranscriptSegment,
	transcriptHash string,
	tmpDir string,
) error {
	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "slicing", w.now()); err != nil {
		return err
	}

	isDual := hasPrimaryDualTrackAsset(assets)
	allSessionLabels := make(map[string]struct{})
	for _, seg := range segments {
		lbl := strings.TrimSpace(seg.SpeakerLabel)
		if lbl != "" && lbl != stats.SelfSpeakerLabel {
			allSessionLabels[lbl] = struct{}{}
		}
	}
	preSpeakers, err := loadSessionSpeakerState(ctx, w.store.Reader(), sess.ID)
	if err != nil {
		return fmt.Errorf("load pre-slice speaker state for %s: %w", sess.ID, err)
	}

	var (
		crossAlignedLabel string
		crossAlignedSlice voiceprint.PreparedSlice
		hasCrossAligned   bool
	)
	if !isDual {
		extIn, dualIns, loadErr := w.store.LoadDedupAnalysisInputs(ctx, sess.ID, "")
		if loadErr == nil && len(dualIns) > 0 && len(extIn.Segments) > 0 {
			analysis := dedup.Analyze(extIn, dualIns, dedup.DefaultOptions())
			if match, ok := selectStrongSelfSpeakerMatch(analysis.SelfSpeakerMatches); ok {
				preSelfSpeakerID, preSelfDisplayName := loadSelfSpeakerInfo(ctx, w.store.Reader())
				preDraftCtx, draftErr := loadRenameDraftContext(ctx, w.store.Reader(), sess.ID, preSelfSpeakerID, preSelfDisplayName)
				if draftErr != nil {
					return fmt.Errorf("load pre-slice rename draft context for %s: %w", sess.ID, draftErr)
				}
				curSpk := preSpeakers[match.SpeakerLabel]
				skipCrossSelf := (curSpk.confirmedAt != "" && curSpk.speakerID != "" && !curSpk.isSelf) ||
					curSpk.resolutionSource == "dismissed" ||
					preDraftCtx.rejectedSelf[match.SpeakerLabel]
				if !skipCrossSelf {
					alignedSl, slicedOK, sliceErr := voiceprint.ExtractAlignedSpeakerSlice(
						ctx, w.ffmpegBin, w.dataDir, sess, assets, segments, match.SpeakerLabel, match.AlignedSegments, tmpDir,
					)
					if sliceErr != nil {
						return fmt.Errorf("slice aligned cross-channel self %s: %w", match.SpeakerLabel, sliceErr)
					}
					if slicedOK {
						crossAlignedLabel = match.SpeakerLabel
						crossAlignedSlice = alignedSl
						hasCrossAligned = true
					}
				}
			}
		}
	}

	var prepared []voiceprint.PreparedSlice
	if hasCrossAligned {
		var otherLabels []string
		seenLbl := make(map[string]bool)
		for _, seg := range segments {
			lbl := strings.TrimSpace(seg.SpeakerLabel)
			if lbl == "" || lbl == crossAlignedLabel || seenLbl[lbl] {
				continue
			}
			seenLbl[lbl] = true
			otherLabels = append(otherLabels, lbl)
		}
		if len(otherLabels) > 0 {
			otherSlices, err := voiceprint.ExtractSpeakerSlices(
				ctx, w.ffmpegBin, w.dataDir, sess, assets, segments, otherLabels, tmpDir,
			)
			if err != nil {
				return fmt.Errorf("slice session %s for voiceprint: %w", sess.ID, err)
			}
			prepared = append(prepared, otherSlices...)
		}
		prepared = append(prepared, crossAlignedSlice)
	} else {
		prepared, err = voiceprint.ExtractSpeakerSlices(
			ctx, w.ffmpegBin, w.dataDir, sess, assets, segments, nil, tmpDir,
		)
		if err != nil {
			return fmt.Errorf("slice session %s for voiceprint: %w", sess.ID, err)
		}
	}

	if len(prepared) == 0 {
		return w.store.CommitVoiceprintJobWithSnapshot(ctx, job.ID, job.LeaseToken, transcriptHash, w.now(), func(tx *sql.Tx, curSess db.Session, nowStr string) (string, string, error) {
			if curSess.Status != "done" || curSess.Kind == db.SessionKindMediaOrNoise {
				return "skipped_noise", "", nil
			}
			if curSess.DuplicateOfSessionID != "" {
				return "stale_folded", "cold_start_self", nil
			}
			if err := db.RecordVoiceprintAttemptTx(ctx, tx, curSess.ID, vpModelID, "done_empty", nowStr); err != nil {
				return "", "", err
			}
			return "done_empty", "", nil
		})
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "extracting", w.now()); err != nil {
		return err
	}

	sliceInputs := make([]voiceprint.SliceInput, len(prepared))
	prepByLabel := make(map[string]voiceprint.PreparedSlice, len(prepared))
	for i, p := range prepared {
		sliceInputs[i] = voiceprint.SliceInput{
			SpeakerLabel: p.SpeakerLabel,
			AudioPath:    p.AudioPath,
			SourceType:   p.SourceType,
		}
		prepByLabel[p.SpeakerLabel] = p
	}

	vpCfg := rt.voiceprint
	extractCtx, cancel := context.WithTimeout(ctx, vpCfg.Timeout)
	defer cancel()

	resp, err := vpCfg.Extractor.Extract(extractCtx, sliceInputs)
	if err != nil {
		return fmt.Errorf("extract voiceprint embeddings for %s: %w", sess.ID, err)
	}
	if err := validateExtractResponse(resp, vpModelID, prepByLabel); err != nil {
		return fmt.Errorf("invalid extractor response for %s: %w", sess.ID, err)
	}

	if err := w.store.UpdateJobStage(ctx, job.ID, job.LeaseToken, "matching", w.now()); err != nil {
		return err
	}

	effModelID := cmp.Or(strings.TrimSpace(resp.ModelID), vpModelID)

	return w.store.CommitVoiceprintJobWithSnapshot(ctx, job.ID, job.LeaseToken, transcriptHash, w.now(), func(tx *sql.Tx, curSess db.Session, nowStr string) (string, string, error) {
		if curSess.Status != "done" || curSess.Kind == db.SessionKindMediaOrNoise {
			return "skipped_noise", "", nil
		}
		if curSess.DuplicateOfSessionID != "" {
			return "stale_folded", "cold_start_self", nil
		}

		verifiedRows, err := db.ListVerifiedEmbeddingsTx(ctx, tx, effModelID)
		if err != nil {
			return "", "", err
		}
		gallery := make([]voiceprint.GallerySample, 0, len(verifiedRows))
		for _, row := range verifiedRows {
			// Exclude current session's own embeddings so unfolding a previously
			// enrolled duplicate can never self-match at 1.0.
			if row.SessionID == curSess.ID {
				continue
			}
			vec, decErr := voiceprint.DecodeVectorBlob(row.VectorBlob, row.Dim)
			if decErr != nil {
				continue
			}
			gallery = append(gallery, voiceprint.GallerySample{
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

		existingSpeakers, err := loadSessionSpeakerState(ctx, tx, curSess.ID)
		if err != nil {
			return "", "", err
		}
		selfSpeakerID, selfDisplayName := loadSelfSpeakerInfo(ctx, tx)

		draftCtx, err := loadRenameDraftContext(ctx, tx, curSess.ID, selfSpeakerID, selfDisplayName)
		if err != nil {
			return "", "", err
		}

		var cachedSelf *db.Speaker
		ensureSelf := func() (db.Speaker, error) {
			if cachedSelf != nil {
				return *cachedSelf, nil
			}
			sObj, err := db.EnsureSelfSpeakerTx(ctx, tx, nowStr)
			if err != nil {
				return db.Speaker{}, err
			}
			cachedSelf = &sObj
			return sObj, nil
		}

		baseThresholds := vpCfg.Thresholds
		baseThresholds.AutoBindSelf = baseThresholds.AutoBindSelf && !isDual

		newVerifiedInserted := false
		evaluatedLabels := make(map[string]bool, len(resp.Results))

		for _, res := range resp.Results {
			if res.Status != voiceprint.StatusOK || res.SpeechMs < voiceprint.MinUsableSpeechMs || len(res.Vector) == 0 {
				continue
			}
			blob := voiceprint.EncodeVectorBlob(res.Vector)
			if len(blob) == 0 {
				continue
			}
			dim := resp.Dim
			if dim <= 0 {
				dim = len(res.Vector)
			}
			prep, prepOK := prepByLabel[res.SpeakerLabel]
			if !prepOK {
				continue
			}
			evaluatedLabels[res.SpeakerLabel] = true
			curSpk := existingSpeakers[res.SpeakerLabel]

			alreadyVerified, err := db.HasVerifiedEmbeddingTx(ctx, tx, curSess.ID, res.SpeakerLabel, effModelID)
			if err != nil {
				return "", "", err
			}
			revoked, err := db.IsVoiceprintRevokedTx(ctx, tx, curSess.ID, res.SpeakerLabel, effModelID)
			if err != nil {
				return "", "", err
			}

			if isDual && res.SpeakerLabel == stats.SelfSpeakerLabel && prep.IsLeftTrack {
				selfSpk, err := ensureSelf()
				if err != nil {
					return "", "", err
				}
				if !alreadyVerified && !revoked {
					if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
						SessionID:     curSess.ID,
						SpeakerID:     selfSpk.ID,
						SpeakerLabel:  res.SpeakerLabel,
						SourceType:    curSess.SourceType,
						ModelID:       effModelID,
						Dim:           dim,
						VectorBlob:    blob,
						SpeechMs:      res.SpeechMs,
						QualityScore:  res.QualityScore,
						Verified:      true,
						SampleStartMs: prep.SampleStartMs,
						SampleEndMs:   prep.SampleEndMs,
						CreatedAt:     nowStr,
					}, vpCfg.MaxSamplesPerSpeaker); err != nil {
						return "", "", err
					}
					newVerifiedInserted = true
				}
				if err := upsertSessionSpeakerBindingTx(ctx, tx, curSess.ID, res.SpeakerLabel, selfSpk.ID, selfSpk.DisplayName, "dual_track", 1.0, cmp.Or(curSpk.confirmedAt, nowStr), nowStr); err != nil {
					return "", "", err
				}
				if err := deletePendingSystemRenameDraftsTx(ctx, tx, curSess.ID, res.SpeakerLabel, false); err != nil {
					return "", "", err
				}
				continue
			}

			if curSpk.confirmedAt != "" && curSpk.speakerID != "" {
				if hasCrossAligned && res.SpeakerLabel == crossAlignedLabel && !curSpk.isSelf {
					continue
				}
				if alreadyVerified || revoked {
					continue
				}
				if hasNewPrimaryAssetAfter(assets, curSpk.confirmedAt) {
					continue
				}
				if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
					SessionID:     curSess.ID,
					SpeakerID:     curSpk.speakerID,
					SpeakerLabel:  res.SpeakerLabel,
					SourceType:    curSess.SourceType,
					ModelID:       effModelID,
					Dim:           dim,
					VectorBlob:    blob,
					SpeechMs:      res.SpeechMs,
					QualityScore:  res.QualityScore,
					Verified:      true,
					SampleStartMs: prep.SampleStartMs,
					SampleEndMs:   prep.SampleEndMs,
					CreatedAt:     nowStr,
				}, vpCfg.MaxSamplesPerSpeaker); err != nil {
					return "", "", err
				}
				newVerifiedInserted = true
				continue
			}

			if !isDual && hasCrossAligned && res.SpeakerLabel == crossAlignedLabel {
				if curSpk.resolutionSource == "dismissed" || draftCtx.rejectedSelf[res.SpeakerLabel] {
					continue
				}
				selfSpk, err := ensureSelf()
				if err != nil {
					return "", "", err
				}
				if !alreadyVerified && !revoked {
					if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
						SessionID:     curSess.ID,
						SpeakerID:     selfSpk.ID,
						SpeakerLabel:  res.SpeakerLabel,
						SourceType:    curSess.SourceType,
						ModelID:       effModelID,
						Dim:           dim,
						VectorBlob:    blob,
						SpeechMs:      res.SpeechMs,
						QualityScore:  res.QualityScore,
						Verified:      true,
						SampleStartMs: prep.SampleStartMs,
						SampleEndMs:   prep.SampleEndMs,
						CreatedAt:     nowStr,
					}, vpCfg.MaxSamplesPerSpeaker); err != nil {
						return "", "", err
					}
					newVerifiedInserted = true
				}
				if curSpk.confirmedAt == "" {
					if err := upsertSessionSpeakerBindingTx(ctx, tx, curSess.ID, res.SpeakerLabel, selfSpk.ID, selfSpk.DisplayName, "hybrid", 1.0, nowStr, nowStr); err != nil {
						return "", "", err
					}
					if err := deletePendingSystemRenameDraftsTx(ctx, tx, curSess.ID, res.SpeakerLabel, false); err != nil {
						return "", "", err
					}
				}
				continue
			}

			var hint *voiceprint.LLMHint
			if h, ok := draftCtx.llmHints[res.SpeakerLabel]; ok {
				hint = &h
			}
			labelThresholds := baseThresholds
			if curSpk.resolutionSource == "dismissed" || draftCtx.rejectedSelf[res.SpeakerLabel] {
				labelThresholds.AutoBindSelf = false
			}
			effGallery := gallery
			// On dual-track recordings, remote right-track speakers must never match is_self = 1.
			if isDual && !prep.IsLeftTrack {
				effGallery = voiceprint.FilterGalleryExcludeSelf(gallery)
			}
			decision := voiceprint.EvaluateMatch(res.Vector, curSess.SourceType, res.SpeechMs, effGallery, hint, labelThresholds)

			switch decision.Action {
			case voiceprint.ActionAutoBindSelf:
				selfSpk, err := ensureSelf()
				if err != nil {
					return "", "", err
				}
				if err := upsertSessionSpeakerBindingTx(ctx, tx, curSess.ID, res.SpeakerLabel, selfSpk.ID, selfSpk.DisplayName, "voiceprint", decision.Best.Score, "", nowStr); err != nil {
					return "", "", err
				}
				if err := deletePendingSystemRenameDraftsTx(ctx, tx, curSess.ID, res.SpeakerLabel, false); err != nil {
					return "", "", err
				}
				if !alreadyVerified {
					if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
						SessionID:     curSess.ID,
						SpeakerID:     "",
						SpeakerLabel:  res.SpeakerLabel,
						SourceType:    curSess.SourceType,
						ModelID:       effModelID,
						Dim:           dim,
						VectorBlob:    blob,
						SpeechMs:      res.SpeechMs,
						QualityScore:  res.QualityScore,
						Verified:      false,
						SampleStartMs: prep.SampleStartMs,
						SampleEndMs:   prep.SampleEndMs,
						CreatedAt:     nowStr,
					}, 0); err != nil {
						return "", "", err
					}
				}

			case voiceprint.ActionDraftRename:
				if curSpk.resolutionSource == "voiceprint" && curSpk.confirmedAt == "" {
					if err := clearUnconfirmedVoiceprintBindingTx(ctx, tx, curSess.ID, res.SpeakerLabel, nowStr); err != nil {
						return "", "", err
					}
					curSpk.speakerID = ""
					curSpk.displayName = ""
					curSpk.resolutionSource = ""
				}
				if decision.StoreUnmatched && !alreadyVerified {
					if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
						SessionID:     curSess.ID,
						SpeakerID:     "",
						SpeakerLabel:  res.SpeakerLabel,
						SourceType:    curSess.SourceType,
						ModelID:       effModelID,
						Dim:           dim,
						VectorBlob:    blob,
						SpeechMs:      res.SpeechMs,
						QualityScore:  res.QualityScore,
						Verified:      false,
						SampleStartMs: prep.SampleStartMs,
						SampleEndMs:   prep.SampleEndMs,
						CreatedAt:     nowStr,
					}, 0); err != nil {
						return "", "", err
					}
				}
				if decision.Best != nil && !draftCtx.isRejectedCandidate(res.SpeakerLabel, *decision.Best) {
					if err := upsertVoiceprintRenameDraftTx(ctx, tx, curSess.ID, res.SpeakerLabel, curSpk.displayName, res.SpeechMs, prep, decision, hint, nowStr); err != nil {
						return "", "", err
					}
				}

			default:
				if curSpk.resolutionSource == "voiceprint" && curSpk.confirmedAt == "" {
					if err := clearUnconfirmedVoiceprintBindingTx(ctx, tx, curSess.ID, res.SpeakerLabel, nowStr); err != nil {
						return "", "", err
					}
				}
				if decision.StoreUnmatched && !alreadyVerified {
					if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
						SessionID:     curSess.ID,
						SpeakerID:     "",
						SpeakerLabel:  res.SpeakerLabel,
						SourceType:    curSess.SourceType,
						ModelID:       effModelID,
						Dim:           dim,
						VectorBlob:    blob,
						SpeechMs:      res.SpeechMs,
						QualityScore:  res.QualityScore,
						Verified:      false,
						SampleStartMs: prep.SampleStartMs,
						SampleEndMs:   prep.SampleEndMs,
						CreatedAt:     nowStr,
					}, 0); err != nil {
						return "", "", err
					}
				}
			}
		}

		attemptStage := "done"
		if !isDual {
			relevantUnconfirmed := 0
			evaluatedRelevant := 0
			for lbl := range allSessionLabels {
				curSpk := existingSpeakers[lbl]
				if (curSpk.confirmedAt != "" && curSpk.speakerID != "") || curSpk.resolutionSource == "dismissed" {
					continue
				}
				relevantUnconfirmed++
				if evaluatedLabels[lbl] {
					evaluatedRelevant++
				}
			}
			// Only mark mono voiceprint attempt as conclusive ('done') when every relevant
			// unconfirmed speaker yielded a usable embedding; otherwise record 'done_partial'
			// so self_participated conservatively stays 1 instead of false-folding.
			if len(evaluatedLabels) == 0 || evaluatedRelevant < relevantUnconfirmed {
				attemptStage = "done_partial"
			}
		}

		if err := db.RecordVoiceprintAttemptTx(ctx, tx, curSess.ID, effModelID, attemptStage, nowStr); err != nil {
			return "", "", err
		}
		if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, curSess.ID, effModelID, nowStr); err != nil {
			return "", "", err
		}
		if newVerifiedInserted {
			if _, err := voiceprint.RunRetroactiveMatchTx(ctx, tx, effModelID, vpCfg.Thresholds, nowStr); err != nil {
				return "", "", err
			}
		}
		return "done", "", nil
	})
}

func validateExtractResponse(resp voiceprint.ExtractResponse, configuredModelID string, requested map[string]voiceprint.PreparedSlice) error {
	configuredModelID = strings.TrimSpace(configuredModelID)
	respModelID := strings.TrimSpace(resp.ModelID)
	if configuredModelID != "" && respModelID != "" && respModelID != configuredModelID {
		return fmt.Errorf("extractor returned model_id %q, expected %q", respModelID, configuredModelID)
	}
	seen := make(map[string]bool, len(resp.Results))
	for i, res := range resp.Results {
		lbl := strings.TrimSpace(res.SpeakerLabel)
		if lbl == "" {
			return fmt.Errorf("extractor result[%d] missing speaker_label", i)
		}
		if _, ok := requested[lbl]; !ok {
			return fmt.Errorf("extractor result[%d] returned unrequested speaker_label %q", i, lbl)
		}
		if seen[lbl] {
			return fmt.Errorf("extractor result[%d] returned duplicate speaker_label %q", i, lbl)
		}
		seen[lbl] = true
	}
	return nil
}

func hasNewPrimaryAssetAfter(assets []db.AudioAsset, confirmedAt string) bool {
	confirmedAt = strings.TrimSpace(confirmedAt)
	if confirmedAt == "" {
		return false
	}
	primaryCount := 0
	for _, a := range assets {
		if a.Role == "primary" {
			primaryCount++
		}
	}
	if primaryCount <= 1 {
		return false
	}
	confTime, confOK := parseRFC3339UTC(confirmedAt)
	for _, a := range assets {
		if a.Role != "primary" || strings.TrimSpace(a.CreatedAt) == "" {
			continue
		}
		if assetTime, aOK := parseRFC3339UTC(a.CreatedAt); confOK && aOK {
			if assetTime.After(confTime) {
				return true
			}
		} else if a.CreatedAt > confirmedAt {
			return true
		}
	}
	return false
}

func parseRFC3339UTC(raw string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func selectStrongSelfSpeakerMatch(matches []dedup.SpeakerSelfMatch) (dedup.SpeakerSelfMatch, bool) {
	if len(matches) == 0 {
		return dedup.SpeakerSelfMatch{}, false
	}
	ranked := slices.Clone(matches)
	slices.SortFunc(ranked, func(a, b dedup.SpeakerSelfMatch) int {
		if c := cmp.Compare(b.MatchedChars, a.MatchedChars); c != 0 {
			return c
		}
		if c := cmp.Compare(b.MatchRatio, a.MatchRatio); c != 0 {
			return c
		}
		return cmp.Compare(a.SpeakerLabel, b.SpeakerLabel)
	})
	best := ranked[0]
	if strings.TrimSpace(best.SpeakerLabel) == "" || best.MatchedChars < coldStartMinMatchedChars || best.MatchRatio < coldStartMinMatchRatio {
		return dedup.SpeakerSelfMatch{}, false
	}
	if len(ranked) >= 2 {
		second := ranked[1]
		clearCharLead := best.MatchedChars >= 2*second.MatchedChars
		clearRatioLead := (best.MatchRatio - second.MatchRatio) >= coldStartMinRatioMargin
		if !clearCharLead && !clearRatioLead {
			return dedup.SpeakerSelfMatch{}, false
		}
	}
	return best, true
}

func hasPrimaryDualTrackAsset(assets []db.AudioAsset) bool {
	for _, a := range assets {
		if a.Role == "primary" && a.ChannelLayout == "dual_me_remote" {
			return true
		}
	}
	return false
}

type sessionSpeakerState struct {
	speakerID        string
	displayName      string
	isSelf           bool
	resolutionSource string
	confirmedAt      string
}

type rowQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func loadSelfSpeakerInfo(ctx context.Context, q rowQuerier) (string, string) {
	var selfSpeakerID, selfDisplayName string
	_ = q.QueryRowContext(ctx, `SELECT id, display_name FROM speakers WHERE is_self = 1 ORDER BY created_at ASC, id ASC LIMIT 1`).Scan(&selfSpeakerID, &selfDisplayName)
	return selfSpeakerID, strings.TrimSpace(selfDisplayName)
}

func loadSessionSpeakerState(ctx context.Context, q rowQuerier, sessionID string) (map[string]sessionSpeakerState, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT ss.speaker_label, ss.speaker_id, ss.display_name, COALESCE(spk.is_self, 0), ss.resolution_source, ss.confirmed_at
		FROM session_speakers ss
		LEFT JOIN speakers spk ON spk.id = ss.speaker_id
		WHERE ss.session_id = ?
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load session speaker state: %w", err)
	}
	defer rows.Close()

	out := make(map[string]sessionSpeakerState)
	for rows.Next() {
		var (
			label     string
			st        sessionSpeakerState
			spkID     sql.NullString
			isSelfInt int
		)
		if err := rows.Scan(&label, &spkID, &st.displayName, &isSelfInt, &st.resolutionSource, &st.confirmedAt); err != nil {
			return nil, fmt.Errorf("scan session speaker state: %w", err)
		}
		if spkID.Valid {
			st.speakerID = spkID.String
		}
		st.isSelf = isSelfInt != 0
		out[label] = st
	}
	return out, rows.Err()
}

type renamePairKey struct {
	label string
	name  string
}

type renameSpeakerIDKey struct {
	label     string
	speakerID string
}

type renameDraftContext struct {
	llmHints           map[string]voiceprint.LLMHint
	rejectedSpeakerIDs map[renameSpeakerIDKey]bool
	rejectedNames      map[renamePairKey]bool
	rejectedSelf       map[string]bool
}

func (c renameDraftContext) isRejectedCandidate(speakerLabel string, cand voiceprint.MatchCandidate) bool {
	if cand.IsSelf && c.rejectedSelf[speakerLabel] {
		return true
	}
	if spkID := strings.TrimSpace(cand.SpeakerID); spkID != "" && c.rejectedSpeakerIDs[renameSpeakerIDKey{label: speakerLabel, speakerID: spkID}] {
		return true
	}
	if name := strings.TrimSpace(cand.DisplayName); name != "" && c.rejectedNames[renamePairKey{label: speakerLabel, name: name}] {
		return true
	}
	return false
}

func loadRenameDraftContext(
	ctx context.Context,
	q rowQuerier,
	sessionID string,
	selfSpeakerID string,
	selfDisplayName string,
) (renameDraftContext, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT payload_json, reason, status, source
		FROM edit_drafts
		WHERE session_id = ? AND edit_type = 'rename_speaker'
		ORDER BY created_at DESC, id DESC
	`, sessionID)
	if err != nil {
		return renameDraftContext{}, fmt.Errorf("load rename_speaker drafts context: %w", err)
	}
	defer rows.Close()

	out := renameDraftContext{
		llmHints:           make(map[string]voiceprint.LLMHint),
		rejectedSpeakerIDs: make(map[renameSpeakerIDKey]bool),
		rejectedNames:      make(map[renamePairKey]bool),
		rejectedSelf:       make(map[string]bool),
	}
	for rows.Next() {
		var payloadJSON, reason, status, source string
		if err := rows.Scan(&payloadJSON, &reason, &status, &source); err != nil {
			return renameDraftContext{}, fmt.Errorf("scan rename_speaker draft context: %w", err)
		}
		var p voiceprint.RenameSpeakerDraftPayload
		if err := json.Unmarshal([]byte(payloadJSON), &p); err != nil {
			continue
		}
		lbl := strings.TrimSpace(p.SpeakerLabel)
		name := strings.TrimSpace(p.DisplayName)
		spkID := strings.TrimSpace(p.SpeakerID)
		if lbl == "" {
			continue
		}
		if status == "rejected" {
			if spkID != "" {
				out.rejectedSpeakerIDs[renameSpeakerIDKey{label: lbl, speakerID: spkID}] = true
			} else if name != "" {
				out.rejectedNames[renamePairKey{label: lbl, name: name}] = true
			}
			if (selfSpeakerID != "" && spkID == selfSpeakerID) ||
				name == stats.SelfDisplayName || name == stats.SelfSpeakerLabel ||
				(selfDisplayName != "" && name == selfDisplayName) {
				out.rejectedSelf[lbl] = true
			}
		}
		if status == "pending_review" {
			if source == "pipeline" && name != "" {
				if _, exists := out.llmHints[lbl]; !exists {
					out.llmHints[lbl] = voiceprint.LLMHint{
						DisplayName: name,
						Reason:      reason,
					}
				}
			} else if p.LLMHint != "" {
				if _, exists := out.llmHints[lbl]; !exists {
					out.llmHints[lbl] = voiceprint.LLMHint{
						DisplayName: p.LLMHint,
						Reason:      reason,
					}
				}
			}
		}
	}
	return out, rows.Err()
}

func upsertSessionSpeakerBindingTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, speakerLabel, speakerID, displayName, source string,
	confidence float64,
	confirmedAt, nowStr string,
) error {
	var spkID any
	if strings.TrimSpace(speakerID) != "" {
		spkID = strings.TrimSpace(speakerID)
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE session_speakers
		SET speaker_id = ?,
		    display_name = ?,
		    resolution_source = ?,
		    confidence = ?,
		    confirmed_at = ?,
		    updated_at = ?
		WHERE session_id = ? AND speaker_label = ?
	`, spkID, displayName, source, confidence, confirmedAt, nowStr, sessionID, speakerLabel)
	if err != nil {
		return fmt.Errorf("update session_speakers binding (%s/%s): %w", sessionID, speakerLabel, err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_speakers (
			session_id, speaker_label, speaker_id, display_name,
			talk_duration_ms, turn_count, talk_ratio,
			resolution_source, confidence, confirmed_at, updated_at
		) VALUES (?, ?, ?, ?, 0, 0, 0, ?, ?, ?, ?)
	`, sessionID, speakerLabel, spkID, displayName, source, confidence, confirmedAt, nowStr); err != nil {
		return fmt.Errorf("insert session_speakers binding (%s/%s): %w", sessionID, speakerLabel, err)
	}
	return nil
}

func clearUnconfirmedVoiceprintBindingTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel, nowStr string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE session_speakers
		SET speaker_id = NULL,
		    display_name = '',
		    resolution_source = '',
		    confidence = 0,
		    updated_at = ?
		WHERE session_id = ? AND speaker_label = ? AND resolution_source = 'voiceprint' AND confirmed_at = ''
	`, nowStr, sessionID, speakerLabel); err != nil {
		return fmt.Errorf("clear stale voiceprint binding (%s/%s): %w", sessionID, speakerLabel, err)
	}
	return nil
}

func deletePendingSystemRenameDraftsTx(ctx context.Context, tx *sql.Tx, sessionID, speakerLabel string, preservePipeline bool) error {
	query := `
		SELECT id, payload_json
		FROM edit_drafts
		WHERE session_id = ?
		  AND edit_type = 'rename_speaker'
		  AND status = 'pending_review'
		  AND source IN ('pipeline', 'voiceprint', 'hybrid')
	`
	if preservePipeline {
		query = `
			SELECT id, payload_json
			FROM edit_drafts
			WHERE session_id = ?
			  AND edit_type = 'rename_speaker'
			  AND status = 'pending_review'
			  AND source IN ('voiceprint', 'hybrid')
		`
	}
	rows, err := tx.QueryContext(ctx, query, sessionID)
	if err != nil {
		return fmt.Errorf("query existing pending system rename drafts: %w", err)
	}
	var toDelete []string
	for rows.Next() {
		var id, payloadJSON string
		if err := rows.Scan(&id, &payloadJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan existing pending system rename draft: %w", err)
		}
		var p voiceprint.RenameSpeakerDraftPayload
		if err := json.Unmarshal([]byte(payloadJSON), &p); err == nil && strings.TrimSpace(p.SpeakerLabel) == speakerLabel {
			toDelete = append(toDelete, id)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range toDelete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, id); err != nil {
			return fmt.Errorf("delete pending system rename draft %s: %w", id, err)
		}
	}
	return nil
}

func upsertVoiceprintRenameDraftTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID, speakerLabel, currentDisplay string,
	speechMs int64,
	prep voiceprint.PreparedSlice,
	decision voiceprint.MatchDecision,
	llmHint *voiceprint.LLMHint,
	nowStr string,
) error {
	// When voiceprint conflicts with an LLM pipeline draft, preserve the pending
	// pipeline draft so the operator retains both candidates.
	if err := deletePendingSystemRenameDraftsTx(ctx, tx, sessionID, speakerLabel, decision.Conflict); err != nil {
		return err
	}

	payload := voiceprint.RenameSpeakerDraftPayload{
		SpeakerLabel:   speakerLabel,
		DisplayName:    decision.Best.DisplayName,
		SpeakerID:      decision.Best.SpeakerID,
		Confidence:     decision.Best.Score,
		Margin:         decision.Margin,
		SpeechMs:       speechMs,
		Attribution:    decision.Attribution,
		Conflict:       decision.Conflict,
		ConflictReason: decision.ConflictReason,
		Candidates:     decision.Candidates,
		SampleStartMs:  prep.SampleStartMs,
		SampleEndMs:    prep.SampleEndMs,
	}
	if llmHint != nil {
		payload.LLMHint = strings.TrimSpace(llmHint.DisplayName)
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal voiceprint rename draft payload: %w", err)
	}
	baseBytes, err := json.Marshal(struct {
		DisplayName string `json:"display_name"`
	}{DisplayName: currentDisplay})
	if err != nil {
		return fmt.Errorf("marshal voiceprint rename base snapshot: %w", err)
	}

	reason := fmt.Sprintf("声纹匹配「%s」（相似度 %.2f，有效语音 %.1fs）", decision.Best.DisplayName, decision.Best.Score, float64(speechMs)/1000.0)
	if decision.Conflict && decision.ConflictReason != "" {
		reason = decision.ConflictReason
	} else if decision.Attribution == "hybrid" {
		reason = fmt.Sprintf("声纹与 LLM 共同确认「%s」（相似度 %.2f，有效语音 %.1fs）", decision.Best.DisplayName, decision.Best.Score, float64(speechMs)/1000.0)
	}

	fromLabel := cmp.Or(strings.TrimSpace(currentDisplay), speakerLabel)
	diffPreview := fmt.Sprintf("%s: %s -> %s", speakerLabel, fromLabel, decision.Best.DisplayName)
	source := cmp.Or(decision.Attribution, "voiceprint")

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO edit_drafts (
			id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at
		) VALUES (?, ?, 'rename_speaker', ?, ?, ?, 'pending_review', ?, ?, ?)
	`, uuid.NewV7().String(), sessionID, string(payloadBytes), diffPreview, reason, source, string(baseBytes), nowStr); err != nil {
		return fmt.Errorf("insert voiceprint rename draft: %w", err)
	}
	return nil
}
