package service

import (
	"cmp"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/stats"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

var errUnsafeArchivePath = errors.New("unsafe archive path")

type UpdateSessionInput struct {
	Title          *string
	Kind           *string
	Tags           *[]string
	Summary        *string
	KeyConclusions *[]string
	Undeduplicate  *bool
}

func (s *Service) UpdateSession(ctx context.Context, sessionID string, in UpdateSessionInput) (SessionOverview, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SessionOverview{}, validationErrorf("session_id is required")
	}

	var (
		setClauses []string
		args       []any
	)

	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		if title == "" {
			return SessionOverview{}, validationErrorf("title must not be empty")
		}
		setClauses = append(setClauses, "title = ?")
		args = append(args, title)
	}

	clearsDuplicate := false
	if in.Undeduplicate != nil {
		if !*in.Undeduplicate {
			return SessionOverview{}, validationErrorf("undeduplicate must be true")
		}
		setClauses = append(setClauses, "duplicate_of_session_id = ''", "dedup_dismissed = 1")
		clearsDuplicate = true
	}

	if in.Kind != nil {
		kind := strings.ToLower(strings.TrimSpace(*in.Kind))
		if !db.IsValidSessionKind(kind) {
			return SessionOverview{}, validationErrorf("invalid kind %q (expected meeting, conversation, voice_note, or media_or_noise)", *in.Kind)
		}
		setClauses = append(setClauses, "kind = ?")
		args = append(args, kind)
		if kind == db.SessionKindMediaOrNoise && !clearsDuplicate {
			setClauses = append(setClauses, "duplicate_of_session_id = ''")
		}
	}

	if in.Tags != nil {
		cleaned := make([]string, 0, len(*in.Tags))
		for _, rawTag := range *in.Tags {
			tag := strings.TrimSpace(rawTag)
			if tag != "" && !slices.Contains(cleaned, tag) {
				cleaned = append(cleaned, tag)
			}
		}
		rawJSON, err := json.Marshal(cleaned)
		if err != nil {
			return SessionOverview{}, fmt.Errorf("marshal tags: %w", err)
		}
		setClauses = append(setClauses, "tags_json = ?")
		args = append(args, string(rawJSON))
	}

	if in.Summary != nil {
		setClauses = append(setClauses, "summary = ?")
		args = append(args, strings.TrimSpace(*in.Summary))
	}

	if in.KeyConclusions != nil {
		cleaned := make([]string, 0, len(*in.KeyConclusions))
		for _, rawItem := range *in.KeyConclusions {
			if item := strings.TrimSpace(rawItem); item != "" {
				cleaned = append(cleaned, item)
			}
		}
		rawJSON, err := json.Marshal(cleaned)
		if err != nil {
			return SessionOverview{}, fmt.Errorf("marshal key_conclusions: %w", err)
		}
		setClauses = append(setClauses, "key_conclusions_json = ?")
		args = append(args, string(rawJSON))
	}

	if len(setClauses) == 0 {
		return SessionOverview{}, validationErrorf("at least one editable field is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	setClauses = append(setClauses, "updated_at = ?")
	args = append(args, nowStr, sessionID)

	touchesPipelineManagedFields := in.Kind != nil || in.Summary != nil || in.KeyConclusions != nil
	query := "UPDATE sessions SET " + strings.Join(setClauses, ", ") + " WHERE id = ?"
	if err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var prevKind, prevTitle, prevSummary string
		if err := tx.QueryRowContext(ctx, `SELECT kind, title, summary FROM sessions WHERE id = ?`, sessionID).Scan(&prevKind, &prevTitle, &prevSummary); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
			}
			return fmt.Errorf("check session %s: %w", sessionID, err)
		}
		if touchesPipelineManagedFields {
			var hasActiveJob bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM jobs
					WHERE session_id = ?
					  AND job_type != 'voiceprint'
					  AND status IN ('queued', 'processing')
				)
			`, sessionID).Scan(&hasActiveJob); err != nil {
				return fmt.Errorf("check active jobs for session %s: %w", sessionID, err)
			}
			if hasActiveJob {
				return fmt.Errorf("session %q has an active processing job; wait for processing to finish before editing kind, summary, or key conclusions: %w", sessionID, ErrConflict)
			}
		}

		var prevDirectChildren []string
		if in.Kind != nil {
			cRows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE duplicate_of_session_id = ?`, sessionID)
			if err != nil {
				return fmt.Errorf("query direct duplicate children before kind update %s: %w", sessionID, err)
			}
			for cRows.Next() {
				var cid string
				if err := cRows.Scan(&cid); err == nil {
					prevDirectChildren = append(prevDirectChildren, cid)
				}
			}
			_ = cRows.Close()
		}

		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("update session %s: %w", sessionID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("update session %s rows affected: %w", sessionID, err)
		}
		if n == 0 {
			return fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		if in.Kind != nil {
			if err := db.ReconcileSessionDuplicatesTx(ctx, tx, sessionID, nowStr); err != nil {
				return fmt.Errorf("reconcile duplicates after kind update for %s: %w", sessionID, err)
			}
		}
		if in.Title != nil {
			if err := recordManualHotwordDiffTx(ctx, tx, sessionID, prevTitle, strings.TrimSpace(*in.Title), nowStr); err != nil {
				return err
			}
		}
		if in.Summary != nil {
			if err := recordManualHotwordDiffTx(ctx, tx, sessionID, prevSummary, strings.TrimSpace(*in.Summary), nowStr); err != nil {
				return err
			}
		}

		if s.voiceprintEnabled() {
			var (
				sessStatus     string
				sessKind       string
				sessDupOf      string
				primaryAssetID sql.NullString
			)
			if err := tx.QueryRowContext(ctx, `
				SELECT status, kind, duplicate_of_session_id, primary_asset_id
				FROM sessions
				WHERE id = ?
			`, sessionID).Scan(&sessStatus, &sessKind, &sessDupOf, &primaryAssetID); err == nil {
				rescuedFromNoise := prevKind == db.SessionKindMediaOrNoise && sessKind != db.SessionKindMediaOrNoise
				if (clearsDuplicate || rescuedFromNoise) && sessStatus == "done" && sessKind != db.SessionKindMediaOrNoise {
					if err := db.ClearVoiceprintAttemptsTx(ctx, tx, sessionID); err != nil {
						return err
					}
					stage := "queued"
					if sessDupOf != "" {
						stage = "cold_start_self"
					}
					if _, _, err := db.EnqueueVoiceprintJobTx(ctx, tx, sessionID, primaryAssetID.String, stage, nowStr); err != nil {
						return fmt.Errorf("enqueue voiceprint job after session update for %s: %w", sessionID, err)
					}
				}
			}

			for _, cid := range prevDirectChildren {
				var (
					cStatus  string
					cKind    string
					cDupOf   string
					cAssetID sql.NullString
				)
				if err := tx.QueryRowContext(ctx, `
					SELECT status, kind, duplicate_of_session_id, primary_asset_id
					FROM sessions
					WHERE id = ?
				`, cid).Scan(&cStatus, &cKind, &cDupOf, &cAssetID); err == nil {
					if cDupOf == "" && cStatus == "done" && cKind != db.SessionKindMediaOrNoise {
						if err := db.ClearVoiceprintAttemptsTx(ctx, tx, cid); err != nil {
							return err
						}
						if _, _, err := db.EnqueueVoiceprintJobTx(ctx, tx, cid, cAssetID.String, "queued", nowStr); err != nil {
							return fmt.Errorf("enqueue voiceprint job for unfolded duplicate %s: %w", cid, err)
						}
					}
				}
			}
		}
		return nil
	}); err != nil {
		return SessionOverview{}, err
	}

	return s.GetSessionOverview(ctx, sessionID)
}

type RenameSpeakerOutput struct {
	SessionID                string  `json:"session_id"`
	SpeakerLabel             string  `json:"speaker_label"`
	SpeakerID                string  `json:"speaker_id,omitempty"`
	DisplayName              string  `json:"display_name"`
	IsSelf                   bool    `json:"is_self,omitzero"`
	ResolutionSource         string  `json:"resolution_source,omitempty"`
	Confidence               float64 `json:"confidence,omitzero"`
	ConfirmedAt              string  `json:"confirmed_at,omitempty"`
	RetroactiveDraftsCreated int     `json:"retroactive_drafts_created,omitzero"`
}

func (s *Service) RenameSessionSpeaker(ctx context.Context, sessionID, speakerLabel, displayName string) (RenameSpeakerOutput, error) {
	return s.AssignSessionSpeaker(ctx, sessionID, speakerLabel, AssignSpeakerInput{DisplayName: displayName})
}

func (s *Service) AssignSessionSpeaker(ctx context.Context, sessionID, speakerLabel string, in AssignSpeakerInput) (RenameSpeakerOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	speakerLabel = strings.TrimSpace(speakerLabel)
	displayName := strings.TrimSpace(in.DisplayName)
	speakerIDIn := strings.TrimSpace(in.SpeakerID)

	if sessionID == "" {
		return RenameSpeakerOutput{}, validationErrorf("session_id is required")
	}
	if speakerLabel == "" {
		return RenameSpeakerOutput{}, validationErrorf("speaker_label is required")
	}
	if speakerLabel == stats.SelfSpeakerLabel {
		return RenameSpeakerOutput{}, validationErrorf("cannot rename self speaker label %q", stats.SelfSpeakerLabel)
	}
	if !in.Unbind && !in.MarkSelf && speakerIDIn == "" && displayName == "" {
		return RenameSpeakerOutput{}, validationErrorf("display_name, speaker_id, mark_self, or unbind is required")
	}

	nowStr := db.FormatTimestamp(s.now())
	var out RenameSpeakerOutput

	err := s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
			}
			return fmt.Errorf("check session %s: %w", sessionID, err)
		}

		inSessionSpeakers, inSegments, prevDisplayName, err := lookupSessionSpeakerTx(ctx, tx, sessionID, speakerLabel)
		if err != nil {
			return err
		}
		if !inSessionSpeakers && !inSegments {
			return fmt.Errorf("speaker_label %q in session %q: %w", speakerLabel, sessionID, ErrNotFound)
		}

		if in.Unbind {
			if inSessionSpeakers {
				if _, err := tx.ExecContext(ctx, `
					UPDATE session_speakers
					SET speaker_id = NULL, display_name = '',
					    resolution_source = 'dismissed', confidence = 0, confirmed_at = '', updated_at = ?
					WHERE session_id = ? AND speaker_label = ?
				`, nowStr, sessionID, speakerLabel); err != nil {
					return fmt.Errorf("unbind session speaker: %w", err)
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO session_speakers (
						session_id, speaker_label, speaker_id, display_name,
						talk_duration_ms, turn_count, talk_ratio,
						resolution_source, confidence, confirmed_at, updated_at
					) VALUES (?, ?, NULL, '', 0, 0, 0, 'dismissed', 0, '', ?)
				`, sessionID, speakerLabel, nowStr); err != nil {
					return fmt.Errorf("record dismissed session speaker on unbind: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE speaker_embeddings
				SET speaker_id = NULL, verified = 0
				WHERE session_id = ? AND speaker_label = ?
			`, sessionID, speakerLabel); err != nil {
				return fmt.Errorf("demote speaker embeddings on unbind: %w", err)
			}
			if err := cleanupPendingRenameDraftsForSpeakerTx(ctx, tx, sessionID, speakerLabel, ""); err != nil {
				return err
			}
			if err := db.RefreshSessionSemanticChunkSpeakerNameTx(ctx, tx, sessionID, speakerLabel, prevDisplayName, ""); err != nil {
				return err
			}
			if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, s.voiceprintModelID(), nowStr); err != nil {
				return err
			}
			if _, err := db.RestoreFoldedMonoSessionsWithoutSelfGalleryTx(ctx, tx); err != nil {
				return err
			}
			out = RenameSpeakerOutput{
				SessionID:    sessionID,
				SpeakerLabel: speakerLabel,
			}
			return nil
		}

		var (
			speakerID   string
			finalName   string
			finalIsSelf bool
		)
		switch {
		case in.MarkSelf:
			selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, nowStr)
			if err != nil {
				return err
			}
			speakerID = selfSpk.ID
			finalName = selfSpk.DisplayName
			finalIsSelf = true
		case speakerIDIn != "":
			var (
				spkName   string
				isSelfInt int
			)
			if err := tx.QueryRowContext(ctx, `SELECT display_name, is_self FROM speakers WHERE id = ?`, speakerIDIn).Scan(&spkName, &isSelfInt); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("speaker %q: %w", speakerIDIn, ErrNotFound)
				}
				return fmt.Errorf("lookup speaker %s: %w", speakerIDIn, err)
			}
			speakerID = speakerIDIn
			finalName = spkName
			finalIsSelf = isSelfInt != 0
		default:
			speakerID, finalName, finalIsSelf, err = resolveOrUpsertSpeakerByNameTx(ctx, tx, displayName, nowStr)
			if err != nil {
				return err
			}
		}

		if inSessionSpeakers {
			if _, err := tx.ExecContext(ctx, `
				UPDATE session_speakers
				SET speaker_id = ?, display_name = ?,
				    resolution_source = 'manual', confidence = 1.0, confirmed_at = ?, updated_at = ?
				WHERE session_id = ? AND speaker_label = ?
			`, speakerID, finalName, nowStr, nowStr, sessionID, speakerLabel); err != nil {
				return fmt.Errorf("update session speaker: %w", err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (
					session_id, speaker_label, speaker_id, display_name,
					talk_duration_ms, turn_count, talk_ratio,
					resolution_source, confidence, confirmed_at, updated_at
				) VALUES (?, ?, ?, ?, 0, 0, 0, 'manual', 1.0, ?, ?)
			`, sessionID, speakerLabel, speakerID, finalName, nowStr, nowStr); err != nil {
				return fmt.Errorf("insert session speaker: %w", err)
			}
		}

		if err := cleanupPendingRenameDraftsForSpeakerTx(ctx, tx, sessionID, speakerLabel, ""); err != nil {
			return err
		}
		if err := db.RefreshSessionSemanticChunkSpeakerNameTx(ctx, tx, sessionID, speakerLabel, prevDisplayName, finalName); err != nil {
			return err
		}

		if err := db.DemoteConflictingSpeakerEmbeddingsTx(ctx, tx, sessionID, speakerLabel, speakerID); err != nil {
			return err
		}

		var retroCreated int
		vpSnap := s.voiceprintSnapshot()
		if vpSnap.enabled && vpSnap.modelID != "" {
			promotedModels, err := db.PromoteSpeakerEmbeddingTx(ctx, tx, sessionID, speakerLabel, speakerID, vpSnap.modelID, vpSnap.maxSamplesPerSpeaker())
			if err != nil {
				return err
			}
			if len(promotedModels) > 0 {
				retroCreated, err = voiceprint.RunRetroactiveMatchTx(ctx, tx, vpSnap.modelID, vpSnap.cfg.Thresholds, nowStr)
				if err != nil {
					return err
				}
			}
		}
		if _, err := db.RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, vpSnap.modelID, nowStr); err != nil {
			return err
		}
		if _, err := db.RestoreFoldedMonoSessionsWithoutSelfGalleryTx(ctx, tx); err != nil {
			return err
		}

		out = RenameSpeakerOutput{
			SessionID:                sessionID,
			SpeakerLabel:             speakerLabel,
			SpeakerID:                speakerID,
			DisplayName:              finalName,
			IsSelf:                   finalIsSelf,
			ResolutionSource:         "manual",
			Confidence:               1.0,
			ConfirmedAt:              nowStr,
			RetroactiveDraftsCreated: retroCreated,
		}
		return nil
	})
	if err != nil {
		return RenameSpeakerOutput{}, err
	}
	return out, nil
}

type DeleteSessionOutput struct {
	SessionID    string `json:"session_id"`
	Deleted      bool   `json:"deleted"`
	FilesDeleted int    `json:"files_deleted"`
	FilesSkipped int    `json:"files_skipped,omitzero"`
}

func (s *Service) DeleteSession(ctx context.Context, sessionID, archiveDir string) (DeleteSessionOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return DeleteSessionOutput{}, validationErrorf("session_id is required")
	}

	delRes, err := s.store.DeleteSessionWithOptions(ctx, sessionID, s.voiceprintEnabled(), s.now())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return DeleteSessionOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return DeleteSessionOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return DeleteSessionOutput{}, fmt.Errorf("delete session: %w", err)
	}
	exclusivePaths := delRes.ExclusivePaths

	out := DeleteSessionOutput{
		SessionID: sessionID,
		Deleted:   true,
	}

	trimmedArchiveDir := strings.TrimSpace(archiveDir)
	if trimmedArchiveDir == "" || len(exclusivePaths) == 0 {
		return out, nil
	}

	absArchive, err := filepath.Abs(trimmedArchiveDir)
	if err != nil {
		out.FilesSkipped = len(exclusivePaths)
		return out, nil
	}

	for _, storagePath := range exclusivePaths {
		removed, rmErr := s.store.RemoveUnreferencedArchivePath(ctx, storagePath, func() (bool, error) {
			return removeConfinedArchiveFile(absArchive, storagePath)
		})
		if rmErr != nil {
			out.FilesSkipped++
			continue
		}
		if removed {
			out.FilesDeleted++
		}
	}
	return out, nil
}

func removeConfinedArchiveFile(archiveDir, storagePath string) (bool, error) {
	subRel, err := validateArchiveSubPath(storagePath)
	if err != nil {
		return false, err
	}

	cleanArchive := filepath.Clean(archiveDir)
	parentDir := filepath.Dir(cleanArchive)
	baseName := filepath.Base(cleanArchive)
	if cleanArchive == "" || parentDir == cleanArchive || baseName == "" || baseName == "." || baseName == ".." {
		return false, errUnsafeArchivePath
	}

	lstatInfo, err := os.Lstat(cleanArchive)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, errUnsafeArchivePath
	}
	if lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.IsDir() {
		return false, errUnsafeArchivePath
	}

	parentRoot, err := os.OpenRoot(parentDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer parentRoot.Close()

	dirInfo, err := parentRoot.Lstat(baseName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, errUnsafeArchivePath
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() || !os.SameFile(lstatInfo, dirInfo) {
		return false, errUnsafeArchivePath
	}

	root, err := parentRoot.OpenRoot(baseName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, errUnsafeArchivePath
	}
	defer root.Close()

	rootInfo, err := root.Stat(".")
	if err != nil {
		return false, errUnsafeArchivePath
	}
	if !rootInfo.IsDir() || !os.SameFile(lstatInfo, rootInfo) {
		return false, errUnsafeArchivePath
	}

	var (
		prefix   string
		leafInfo os.FileInfo
	)
	for seg := range strings.SplitSeq(subRel, "/") {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		linfo, err := root.Lstat(prefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, errUnsafeArchivePath
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return false, errUnsafeArchivePath
		}
		leafInfo = linfo
	}

	if leafInfo == nil || !leafInfo.Mode().IsRegular() {
		return false, errUnsafeArchivePath
	}

	if err := root.Remove(subRel); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func validateArchiveSubPath(storagePath string) (string, error) {
	if storagePath == "" || strings.ContainsAny(storagePath, "\\\x00") {
		return "", errUnsafeArchivePath
	}
	if strings.HasPrefix(storagePath, "/") || filepath.IsAbs(storagePath) {
		return "", errUnsafeArchivePath
	}
	subRel, ok := strings.CutPrefix(storagePath, "archive/")
	if !ok || subRel == "" {
		return "", errUnsafeArchivePath
	}
	for seg := range strings.SplitSeq(subRel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", errUnsafeArchivePath
		}
	}
	if path.Clean(subRel) != subRel {
		return "", errUnsafeArchivePath
	}
	return subRel, nil
}

type JobItem struct {
	JobID               string `json:"job_id"`
	SessionID           string `json:"session_id"`
	SessionTitle        string `json:"session_title,omitempty"`
	AssetID             string `json:"asset_id"`
	RawRecordingID      string `json:"raw_recording_id,omitempty"`
	JobType             string `json:"job_type"`
	Status              string `json:"status"`
	Stage               string `json:"stage"`
	FailedStage         string `json:"failed_stage,omitempty"`
	Attempts            int    `json:"attempts"`
	MaxAttempts         int    `json:"max_attempts"`
	NextRetryAt         string `json:"next_retry_at,omitempty"`
	LastError           string `json:"last_error,omitempty"`
	CreatedAt           string `json:"created_at"`
	UpdatedAt           string `json:"updated_at"`
	CancelledLeaseToken string `json:"-"`
}

type SessionJobStatus struct {
	JobID        string `json:"job_id"`
	JobType      string `json:"job_type"`
	Status       string `json:"status"`
	Stage        string `json:"stage"`
	FailedStage  string `json:"failed_stage,omitempty"`
	Attempts     int    `json:"attempts"`
	MaxAttempts  int    `json:"max_attempts"`
	ErrorMessage string `json:"error_message,omitempty"`
	UpdatedAt    string `json:"updated_at"`
}

type ListJobsInput struct {
	Status string
	Limit  int
}

func toJobItem(j db.Job) JobItem {
	var nextRetryAt string
	if j.Status == "queued" && strings.TrimSpace(j.LeaseUntil) != "" {
		nextRetryAt = j.LeaseUntil
	}
	return JobItem{
		JobID:          j.ID,
		SessionID:      j.SessionID,
		SessionTitle:   j.SessionTitle,
		AssetID:        j.AssetID,
		RawRecordingID: j.RawRecordingID,
		JobType:        j.JobType,
		Status:         j.Status,
		Stage:          j.Stage,
		FailedStage:    j.FailedStage,
		Attempts:       j.Attempts,
		MaxAttempts:    j.MaxAttempts,
		NextRetryAt:    nextRetryAt,
		LastError:      j.LastError,
		CreatedAt:      j.CreatedAt,
		UpdatedAt:      j.UpdatedAt,
	}
}

func (s *Service) GetSessionLatestJob(ctx context.Context, sessionID string) (*SessionJobStatus, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, validationErrorf("session_id is required")
	}
	job, ok, err := s.store.GetSessionLatestJob(ctx, sessionID)
	if err != nil {
		if valErr, isVal := errors.AsType[*db.ValidationError](err); isVal {
			return nil, &ValidationError{Msg: valErr.Msg}
		}
		return nil, fmt.Errorf("get session latest job: %w", err)
	}
	if !ok {
		return nil, nil
	}
	return &SessionJobStatus{
		JobID:        job.ID,
		JobType:      job.JobType,
		Status:       job.Status,
		Stage:        job.Stage,
		FailedStage:  job.FailedStage,
		Attempts:     job.Attempts,
		MaxAttempts:  job.MaxAttempts,
		ErrorMessage: job.LastError,
		UpdatedAt:    job.UpdatedAt,
	}, nil
}

type RawRecordingItem struct {
	RawRecordingID       string `json:"raw_recording_id"`
	OriginalFilename     string `json:"original_filename"`
	SourceType           string `json:"source_type"`
	SourceApp            string `json:"source_app,omitempty"`
	DeviceName           string `json:"device_name,omitempty"`
	Codec                string `json:"codec"`
	DurationMs           int64  `json:"duration_ms"`
	ByteSize             int64  `json:"byte_size"`
	StartedAt            string `json:"started_at"`
	EndedAt              string `json:"ended_at"`
	Status               string `json:"status"`
	EffectiveStatus      string `json:"effective_status"`
	DoneEmpty            bool   `json:"done_empty,omitzero"`
	EpisodeCount         int    `json:"episode_count"`
	ArchiveExists        bool   `json:"archive_exists"`
	AudioPruned          bool   `json:"audio_pruned,omitzero"`
	LatestJobID          string `json:"latest_job_id,omitempty"`
	LatestJobStatus      string `json:"latest_job_status,omitempty"`
	LatestJobStage       string `json:"latest_job_stage,omitempty"`
	LatestJobFailedStage string `json:"latest_job_failed_stage,omitempty"`
	LatestJobError       string `json:"latest_job_error,omitempty"`
	CreatedAt            string `json:"created_at"`
	UpdatedAt            string `json:"updated_at"`
}

type ListRawRecordingsInput struct {
	Status     string
	Limit      int
	ArchiveDir string
}

func (s *Service) ListRawRecordings(ctx context.Context, in ListRawRecordingsInput) ([]RawRecordingItem, error) {
	rows, err := s.store.ListRawRecordings(ctx, in.Status, in.Limit)
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return nil, &ValidationError{Msg: valErr.Msg}
		}
		return nil, fmt.Errorf("list raw recordings: %w", err)
	}
	absArchive := ""
	if resolvedArchive := s.effectiveArchiveDir(in.ArchiveDir); resolvedArchive != "" {
		if abs, absErr := filepath.Abs(resolvedArchive); absErr == nil {
			absArchive = abs
		}
	}
	out := make([]RawRecordingItem, len(rows))
	for i, r := range rows {
		doneEmpty := r.Status == "done" && r.EpisodeCount == 0
		effStatus := r.Status
		if doneEmpty {
			effStatus = "done_empty"
		}
		archiveExists := false
		if !r.AudioPruned && absArchive != "" && strings.TrimSpace(r.StoragePath) != "" {
			diskSize, exists, statErr := statConfinedArchiveFile(absArchive, r.StoragePath)
			archiveExists = statErr == nil && exists && diskSize > 0
		}
		out[i] = RawRecordingItem{
			RawRecordingID:       r.ID,
			OriginalFilename:     r.OriginalFilename,
			SourceType:           r.SourceType,
			SourceApp:            r.SourceApp,
			DeviceName:           r.DeviceName,
			Codec:                r.Codec,
			DurationMs:           r.DurationMs,
			ByteSize:             r.ByteSize,
			StartedAt:            r.StartedAt,
			EndedAt:              r.EndedAt,
			Status:               r.Status,
			EffectiveStatus:      effStatus,
			DoneEmpty:            doneEmpty,
			EpisodeCount:         r.EpisodeCount,
			ArchiveExists:        archiveExists,
			AudioPruned:          r.AudioPruned,
			LatestJobID:          r.LatestJobID,
			LatestJobStatus:      r.LatestJobStatus,
			LatestJobStage:       r.LatestJobStage,
			LatestJobFailedStage: r.LatestJobFailedStage,
			LatestJobError:       r.LatestJobError,
			CreatedAt:            r.CreatedAt,
			UpdatedAt:            r.UpdatedAt,
		}
	}
	return out, nil
}

func (s *Service) ListJobs(ctx context.Context, in ListJobsInput) ([]JobItem, error) {
	rows, err := s.store.ListJobs(ctx, in.Status, in.Limit)
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return nil, &ValidationError{Msg: valErr.Msg}
		}
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	out := make([]JobItem, len(rows))
	for i, j := range rows {
		out[i] = toJobItem(j)
	}
	return out, nil
}

func (s *Service) RetryJob(ctx context.Context, jobID string) (JobItem, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return JobItem{}, validationErrorf("job_id is required")
	}
	job, err := s.store.RetryFailedJob(ctx, jobID, s.now())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobItem{}, fmt.Errorf("job %q: %w", jobID, ErrNotFound)
		}
		if errors.Is(err, db.ErrJobNotRetryable) {
			return JobItem{}, fmt.Errorf("%s: %w", err.Error(), ErrConflict)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return JobItem{}, &ValidationError{Msg: valErr.Msg}
		}
		return JobItem{}, fmt.Errorf("retry job: %w", err)
	}
	return toJobItem(job), nil
}

func (s *Service) CancelJob(ctx context.Context, jobID, reason string) (JobItem, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return JobItem{}, validationErrorf("job_id is required")
	}
	job, prevLeaseToken, err := s.store.CancelJob(ctx, jobID, reason, s.now())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobItem{}, fmt.Errorf("job %q: %w", jobID, ErrNotFound)
		}
		if errors.Is(err, db.ErrJobNotCancellable) {
			return JobItem{}, fmt.Errorf("%s: %w", err.Error(), ErrConflict)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return JobItem{}, &ValidationError{Msg: valErr.Msg}
		}
		return JobItem{}, fmt.Errorf("cancel job: %w", err)
	}
	item := toJobItem(job)
	item.CancelledLeaseToken = prevLeaseToken
	return item, nil
}

type SkipSessionOutput struct {
	SessionID       string                 `json:"session_id"`
	SessionStatus   string                 `json:"session_status"`
	CancelledJobIDs []string               `json:"cancelled_job_ids"`
	CancelledLeases []db.CancelledJobLease `json:"-"`
	Jobs            []JobItem              `json:"jobs"`
}

func (s *Service) SkipSession(ctx context.Context, sessionID, reason string) (SkipSessionOutput, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SkipSessionOutput{}, validationErrorf("session_id is required")
	}
	res, err := s.store.SkipSession(ctx, sessionID, reason, s.now())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SkipSessionOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		if errors.Is(err, db.ErrSessionNotSkippable) {
			return SkipSessionOutput{}, fmt.Errorf("%s: %w", err.Error(), ErrConflict)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return SkipSessionOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return SkipSessionOutput{}, fmt.Errorf("skip session: %w", err)
	}
	jobs := make([]JobItem, len(res.Jobs))
	for i, j := range res.Jobs {
		jobs[i] = toJobItem(j)
	}
	cancelledIDs := res.CancelledJobIDs
	if cancelledIDs == nil {
		cancelledIDs = []string{}
	}
	return SkipSessionOutput{
		SessionID:       res.SessionID,
		SessionStatus:   res.SessionStatus,
		CancelledJobIDs: cancelledIDs,
		CancelledLeases: res.CancelledLeases,
		Jobs:            jobs,
	}, nil
}

type ResliceRawRecordingOutput struct {
	RawRecordingID    string                 `json:"raw_recording_id"`
	Status            string                 `json:"status"`
	DeletedSessionIDs []string               `json:"deleted_session_ids"`
	DeletedCount      int                    `json:"deleted_count"`
	CancelledJobIDs   []string               `json:"cancelled_job_ids"`
	CancelledLeases   []db.CancelledJobLease `json:"-"`
	SliceJob          JobItem                `json:"slice_job"`
}

func (s *Service) ResliceRawRecording(ctx context.Context, rawRecordingID, archiveDir string) (ResliceRawRecordingOutput, error) {
	rawRecordingID = strings.TrimSpace(rawRecordingID)
	if rawRecordingID == "" {
		return ResliceRawRecordingOutput{}, validationErrorf("raw_recording_id is required")
	}

	resolvedArchive := s.effectiveArchiveDir(archiveDir)
	absArchive := ""
	if resolvedArchive != "" {
		abs, err := filepath.Abs(resolvedArchive)
		if err != nil {
			return ResliceRawRecordingOutput{}, fmt.Errorf("resolve archive directory: %w", err)
		}
		absArchive = abs
	}

	res, err := s.store.ResliceRawRecording(ctx, rawRecordingID, db.ResliceRawRecordingOptions{
		EnqueueVoiceprintForUnfolded: s.voiceprintEnabled(),
		Now:                          s.now(),
		CheckArchive: func(raw db.RawRecording) error {
			if absArchive == "" {
				return fmt.Errorf("raw recording %q archive directory is not configured: %w", raw.ID, ErrGone)
			}
			diskSize, exists, statErr := statConfinedArchiveFile(absArchive, raw.StoragePath)
			if statErr != nil || !exists || diskSize <= 0 {
				return fmt.Errorf("raw recording %q archive file is missing or unavailable: %w", raw.ID, ErrGone)
			}
			return nil
		},
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResliceRawRecordingOutput{}, fmt.Errorf("raw recording %q: %w", rawRecordingID, ErrNotFound)
		}
		if errors.Is(err, db.ErrRawArchiveUnavailable) || errors.Is(err, ErrGone) {
			return ResliceRawRecordingOutput{}, fmt.Errorf("%s: %w", err.Error(), ErrGone)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return ResliceRawRecordingOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return ResliceRawRecordingOutput{}, fmt.Errorf("reslice raw recording: %w", err)
	}

	deletedIDs := res.DeletedSessionIDs
	if deletedIDs == nil {
		deletedIDs = []string{}
	}
	cancelledIDs := res.CancelledJobIDs
	if cancelledIDs == nil {
		cancelledIDs = []string{}
	}
	return ResliceRawRecordingOutput{
		RawRecordingID:    res.RawRecordingID,
		Status:            "queued",
		DeletedSessionIDs: deletedIDs,
		DeletedCount:      len(deletedIDs),
		CancelledJobIDs:   cancelledIDs,
		CancelledLeases:   res.CancelledLeases,
		SliceJob:          toJobItem(res.SliceJob),
	}, nil
}

type RetryAllFailedJobsOutput struct {
	RetriedCount int      `json:"retried_count"`
	SkippedCount int      `json:"skipped_count,omitzero"`
	JobIDs       []string `json:"job_ids"`
}

func (s *Service) RetryAllFailedJobs(ctx context.Context) (RetryAllFailedJobsOutput, error) {
	res, err := s.store.RetryAllFailedJobs(ctx, s.now())
	if err != nil {
		return RetryAllFailedJobsOutput{}, fmt.Errorf("retry all failed jobs: %w", err)
	}
	ids := res.JobIDs
	if ids == nil {
		ids = []string{}
	}
	return RetryAllFailedJobsOutput{
		RetriedCount: res.RetriedCount,
		SkippedCount: res.SkippedCount,
		JobIDs:       ids,
	}, nil
}

func (s *Service) RerunSessionStage(ctx context.Context, sessionID, stage string) (JobItem, error) {
	sessionID = strings.TrimSpace(sessionID)
	stage = strings.ToLower(strings.TrimSpace(stage))
	if sessionID == "" {
		return JobItem{}, validationErrorf("session_id is required")
	}
	if stage == "" {
		return JobItem{}, validationErrorf("stage is required (correct, summarize, or embed)")
	}
	if s.runtimeStatusFn != nil {
		st := s.runtimeStatusFn()
		switch stage {
		case "correct":
			if !st.CorrectionEnabled {
				return JobItem{}, fmt.Errorf("transcript correction provider is not configured; cannot rerun correct: %w", ErrConflict)
			}
		case "summarize":
			if !st.LLMConfigured {
				return JobItem{}, fmt.Errorf("LLM provider is not configured; cannot rerun summarize: %w", ErrConflict)
			}
		case "embed":
			if !st.EmbeddingConfigured {
				return JobItem{}, fmt.Errorf("embedding provider is not configured; cannot rerun embed: %w", ErrConflict)
			}
		}
	}
	job, err := s.store.EnqueueSessionStageRerun(ctx, sessionID, stage, s.now())
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobItem{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		if errors.Is(err, db.ErrSessionNotDone) || errors.Is(err, db.ErrSessionHasActiveJob) {
			return JobItem{}, fmt.Errorf("%s: %w", err.Error(), ErrConflict)
		}
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return JobItem{}, &ValidationError{Msg: valErr.Msg}
		}
		return JobItem{}, fmt.Errorf("rerun session stage: %w", err)
	}
	return toJobItem(job), nil
}

const (
	backupFilePrefix      = "heard-backup-"
	backupFileSuffix      = ".db"
	backupTimestampFmt    = "20060102T150405.000Z"
	defaultBackupKeepCnt  = 7
	MaxPruneOlderThanDays = 36500
)

type StorageOpsConfig struct {
	ArchiveDir      string
	BackupDir       string
	BackupKeepCount int
	configured      bool
}

func WithStorageOps(cfg StorageOpsConfig) Option {
	return func(s *Service) {
		s.storageCfg = StorageOpsConfig{
			ArchiveDir:      strings.TrimSpace(cfg.ArchiveDir),
			BackupDir:       strings.TrimSpace(cfg.BackupDir),
			BackupKeepCount: max(0, cfg.BackupKeepCount),
			configured:      true,
		}
	}
}

func (s *Service) effectiveArchiveDir(override string) string {
	return cmp.Or(strings.TrimSpace(override), s.storageCfg.ArchiveDir)
}

func (s *Service) effectiveBackupDir(override string) string {
	if d := cmp.Or(strings.TrimSpace(override), s.storageCfg.BackupDir); d != "" {
		return d
	}
	if dbPath := strings.TrimSpace(s.store.Path()); dbPath != "" {
		return filepath.Join(filepath.Dir(dbPath), "backups")
	}
	return ""
}

type StorageCategoryStats struct {
	Sessions int   `json:"sessions"`
	Files    int   `json:"files"`
	Bytes    int64 `json:"bytes"`
}

type StorageBreakdown struct {
	TotalFiles     int                             `json:"total_files"`
	TotalBytes     int64                           `json:"total_bytes"`
	PrunedSessions int                             `json:"pruned_sessions"`
	Categories     map[string]StorageCategoryStats `json:"categories"`
}

func (s *Service) GetStorageBreakdown(ctx context.Context, archiveDir string) (StorageBreakdown, error) {
	rows, prunedSessions, err := s.store.ListActiveArchiveAssets(ctx)
	if err != nil {
		return StorageBreakdown{}, fmt.Errorf("list active archive assets: %w", err)
	}
	rawRows, err := s.store.ListActiveRawRecordingArchives(ctx)
	if err != nil {
		return StorageBreakdown{}, fmt.Errorf("list active raw recording archives: %w", err)
	}

	resolvedArchive := s.effectiveArchiveDir(archiveDir)
	absArchive := ""
	if resolvedArchive != "" {
		if abs, absErr := filepath.Abs(resolvedArchive); absErr == nil {
			absArchive = abs
		}
	}

	type pathAgg struct {
		hasNormal bool
		hasNoise  bool
		hasDup    bool
		dbBytes   int64
	}
	byPath := make(map[string]*pathAgg)
	sessionsByCat := map[string]map[string]struct{}{
		db.StorageCategoryNormal:          {},
		db.StorageCategoryMediaOrNoise:    {},
		db.StorageCategoryFoldedDuplicate: {},
	}

	for _, r := range rows {
		cat := classifySessionStorageCategory(r.SessionKind, r.DuplicateOfSessionID)
		sessionsByCat[cat][r.SessionID] = struct{}{}

		agg, ok := byPath[r.StoragePath]
		if !ok {
			agg = &pathAgg{dbBytes: r.ByteSize}
			byPath[r.StoragePath] = agg
		} else if r.ByteSize > agg.dbBytes {
			agg.dbBytes = r.ByteSize
		}

		if r.HasActiveRaw || r.SessionStatus != "done" || cat == db.StorageCategoryNormal {
			agg.hasNormal = true
		} else if cat == db.StorageCategoryFoldedDuplicate {
			agg.hasDup = true
		} else {
			agg.hasNoise = true
		}
	}

	// Include active/un-sliced/failed raw_recordings deduplicated by storage_path so large
	// raw archive files without audio_assets are still visible under the protected normal category.
	for _, r := range rawRows {
		agg, ok := byPath[r.StoragePath]
		if !ok {
			byPath[r.StoragePath] = &pathAgg{
				hasNormal: true,
				dbBytes:   r.ByteSize,
			}
			continue
		}
		if r.ByteSize > agg.dbBytes {
			agg.dbBytes = r.ByteSize
		}
		if r.Status == "queued" || r.Status == "processing" {
			agg.hasNormal = true
		}
	}

	cats := map[string]StorageCategoryStats{
		db.StorageCategoryNormal:          {Sessions: len(sessionsByCat[db.StorageCategoryNormal])},
		db.StorageCategoryMediaOrNoise:    {Sessions: len(sessionsByCat[db.StorageCategoryMediaOrNoise])},
		db.StorageCategoryFoldedDuplicate: {Sessions: len(sessionsByCat[db.StorageCategoryFoldedDuplicate])},
	}

	var (
		totalFiles int
		totalBytes int64
	)
	for storagePath, agg := range byPath {
		var fileCat string
		switch {
		case agg.hasNormal:
			fileCat = db.StorageCategoryNormal
		case agg.hasDup && !agg.hasNoise:
			fileCat = db.StorageCategoryFoldedDuplicate
		default:
			fileCat = db.StorageCategoryMediaOrNoise
		}

		var size int64
		if absArchive != "" {
			diskSize, exists, statErr := statConfinedArchiveFile(absArchive, storagePath)
			if statErr == nil && exists {
				size = diskSize
			} else if !exists {
				size = 0
			} else {
				size = max(int64(0), agg.dbBytes)
			}
		} else {
			size = max(int64(0), agg.dbBytes)
		}

		st := cats[fileCat]
		st.Files++
		st.Bytes += size
		cats[fileCat] = st
		totalFiles++
		totalBytes += size
	}

	return StorageBreakdown{
		TotalFiles:     totalFiles,
		TotalBytes:     totalBytes,
		PrunedSessions: prunedSessions,
		Categories:     cats,
	}, nil
}

func classifySessionStorageCategory(kind, duplicateOfSessionID string) string {
	if strings.TrimSpace(duplicateOfSessionID) != "" {
		return db.StorageCategoryFoldedDuplicate
	}
	if strings.EqualFold(strings.TrimSpace(kind), db.SessionKindMediaOrNoise) {
		return db.StorageCategoryMediaOrNoise
	}
	return db.StorageCategoryNormal
}

type PruneStorageInput struct {
	Categories    []string `json:"categories"`
	OlderThanDays int      `json:"older_than_days,omitzero"`
}

type PruneStorageOutput struct {
	Categories     []string `json:"categories"`
	OlderThanDays  int      `json:"older_than_days"`
	SessionsPruned int      `json:"sessions_pruned"`
	FilesDeleted   int      `json:"files_deleted"`
	BytesFreed     int64    `json:"bytes_freed"`
	FilesSkipped   int      `json:"files_skipped,omitzero"`
}

func (s *Service) PruneStorage(ctx context.Context, archiveDir string, in PruneStorageInput) (PruneStorageOutput, error) {
	if len(in.Categories) == 0 {
		return PruneStorageOutput{}, validationErrorf("categories must contain at least one of media_or_noise or folded_duplicate")
	}
	if in.OlderThanDays < 0 || in.OlderThanDays > MaxPruneOlderThanDays {
		return PruneStorageOutput{}, validationErrorf("older_than_days must be between 0 and %d", MaxPruneOlderThanDays)
	}

	normalizedCats := make([]string, 0, len(in.Categories))
	for _, raw := range in.Categories {
		cat := strings.ToLower(strings.TrimSpace(raw))
		if cat != db.StorageCategoryMediaOrNoise && cat != db.StorageCategoryFoldedDuplicate {
			return PruneStorageOutput{}, validationErrorf("invalid prune category %q (expected media_or_noise or folded_duplicate)", raw)
		}
		if !slices.Contains(normalizedCats, cat) {
			normalizedCats = append(normalizedCats, cat)
		}
	}

	now := s.now().UTC()
	var cutoff *time.Time
	if in.OlderThanDays > 0 {
		c := now.AddDate(0, 0, -in.OlderThanDays)
		if c.After(now) {
			return PruneStorageOutput{}, validationErrorf("older_than_days %d produced an invalid future cutoff", in.OlderThanDays)
		}
		cutoff = &c
	}

	var unlinkFn func(storagePath string) (bool, int64, error)
	if resolvedArchive := s.effectiveArchiveDir(archiveDir); resolvedArchive != "" {
		absArchive, err := filepath.Abs(resolvedArchive)
		if err != nil {
			return PruneStorageOutput{}, fmt.Errorf("resolve archive directory: %w", err)
		}
		unlinkFn = func(storagePath string) (bool, int64, error) {
			return removeConfinedArchiveFileWithSize(absArchive, storagePath)
		}
	}

	dbRes, err := s.store.PruneSessionsAudioWithUnlink(ctx, normalizedCats, cutoff, now, unlinkFn)
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return PruneStorageOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return PruneStorageOutput{}, fmt.Errorf("prune session audio: %w", err)
	}

	return PruneStorageOutput{
		Categories:     normalizedCats,
		OlderThanDays:  in.OlderThanDays,
		SessionsPruned: dbRes.SessionsPruned,
		FilesDeleted:   dbRes.FilesDeleted,
		BytesFreed:     dbRes.BytesFreed,
		FilesSkipped:   dbRes.FilesSkipped,
	}, nil
}

func statConfinedArchiveFile(archiveDir, storagePath string) (int64, bool, error) {
	subRel, err := validateArchiveSubPath(storagePath)
	if err != nil {
		return 0, false, err
	}
	root, err := os.OpenRoot(filepath.Clean(archiveDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, false, nil
		}
		return 0, false, err
	}
	defer root.Close()

	var (
		prefix   string
		leafInfo os.FileInfo
	)
	for seg := range strings.SplitSeq(subRel, "/") {
		if prefix == "" {
			prefix = seg
		} else {
			prefix = prefix + "/" + seg
		}
		linfo, err := root.Lstat(prefix)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return 0, false, nil
			}
			return 0, false, errUnsafeArchivePath
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return 0, false, errUnsafeArchivePath
		}
		leafInfo = linfo
	}
	if leafInfo == nil || !leafInfo.Mode().IsRegular() {
		return 0, false, errUnsafeArchivePath
	}
	return leafInfo.Size(), true, nil
}

func removeConfinedArchiveFileWithSize(archiveDir, storagePath string) (bool, int64, error) {
	size, exists, statErr := statConfinedArchiveFile(archiveDir, storagePath)
	if statErr != nil {
		return false, 0, statErr
	}
	if !exists {
		return false, 0, nil
	}
	removed, err := removeConfinedArchiveFile(archiveDir, storagePath)
	if err != nil || !removed {
		return removed, 0, err
	}
	return true, size, nil
}

type BackupInfo struct {
	Filename  string `json:"filename"`
	ByteSize  int64  `json:"byte_size"`
	CreatedAt string `json:"created_at"`
}

type CreateBackupOutput struct {
	Backup           BackupInfo `json:"backup"`
	IntegrityOK      bool       `json:"integrity_ok"`
	PrunedOldBackups int        `json:"pruned_old_backups,omitzero"`
	TotalBackups     int        `json:"total_backups"`
}

func (s *Service) CreateBackup(ctx context.Context, backupDir string, keepCount int) (CreateBackupOutput, error) {
	if err := ctx.Err(); err != nil {
		return CreateBackupOutput{}, err
	}
	dir := s.effectiveBackupDir(backupDir)
	if dir == "" {
		return CreateBackupOutput{}, validationErrorf("backup directory is not configured")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return CreateBackupOutput{}, fmt.Errorf("resolve backup directory: %w", err)
	}
	if keepCount < 0 {
		return CreateBackupOutput{}, validationErrorf("backup keep count must be >= 0")
	}

	s.backupMu.Lock()
	defer s.backupMu.Unlock()

	if err := ctx.Err(); err != nil {
		return CreateBackupOutput{}, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return CreateBackupOutput{}, fmt.Errorf("create backup directory: %w", err)
	}

	now := s.now().UTC()
	filename := backupFilePrefix + now.Format(backupTimestampFmt) + backupFileSuffix
	destPath := filepath.Join(absDir, filename)
	// Avoid same-millisecond filename collisions on rapid sequential triggers.
	// Return immediately on real filesystem errors (e.g. EACCES/EIO) or context cancellation.
	for i := 1; ; i++ {
		if err := ctx.Err(); err != nil {
			return CreateBackupOutput{}, err
		}
		_, statErr := os.Lstat(destPath)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return CreateBackupOutput{}, fmt.Errorf("probe backup destination %q: %w", destPath, statErr)
		}
		filename = fmt.Sprintf("%s%s-%d%s", backupFilePrefix, now.Format(backupTimestampFmt), i, backupFileSuffix)
		destPath = filepath.Join(absDir, filename)
	}

	if err := s.store.BackupTo(ctx, destPath); err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return CreateBackupOutput{}, &ValidationError{Msg: valErr.Msg}
		}
		return CreateBackupOutput{}, fmt.Errorf("create hot backup: %w", err)
	}

	info, err := os.Stat(destPath)
	if err != nil {
		return CreateBackupOutput{}, fmt.Errorf("stat created backup: %w", err)
	}

	pruned, total, rotErr := rotateBackups(absDir, keepCount)
	if rotErr != nil {
		return CreateBackupOutput{}, fmt.Errorf("rotate backups: %w", rotErr)
	}

	return CreateBackupOutput{
		Backup: BackupInfo{
			Filename:  filename,
			ByteSize:  info.Size(),
			CreatedAt: now.Format(time.RFC3339Nano),
		},
		IntegrityOK:      true,
		PrunedOldBackups: pruned,
		TotalBackups:     total,
	}, nil
}

func (s *Service) ListBackups(ctx context.Context, backupDir string) ([]BackupInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir := s.effectiveBackupDir(backupDir)
	if dir == "" {
		return []BackupInfo{}, nil
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve backup directory: %w", err)
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []BackupInfo{}, nil
		}
		return nil, fmt.Errorf("read backup directory: %w", err)
	}

	type listedItem struct {
		info      BackupInfo
		createdAt time.Time
		seq       int
	}
	var items []listedItem
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		createdAt, seq, ok := parseManagedBackupFilename(name)
		if !ok {
			continue
		}
		linfo, lerr := os.Lstat(filepath.Join(absDir, name))
		if lerr != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			continue
		}
		items = append(items, listedItem{
			info: BackupInfo{
				Filename:  name,
				ByteSize:  linfo.Size(),
				CreatedAt: createdAt.Format(time.RFC3339Nano),
			},
			createdAt: createdAt,
			seq:       seq,
		})
	}

	slices.SortFunc(items, func(a, b listedItem) int {
		if c := b.createdAt.Compare(a.createdAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.seq, a.seq); c != 0 {
			return c
		}
		return cmp.Compare(b.info.Filename, a.info.Filename)
	})
	out := make([]BackupInfo, len(items))
	for i, it := range items {
		out[i] = it.info
	}
	return out, nil
}

// parseManagedBackupFilename strictly matches only program-generated snapshot filenames:
//   - heard-backup-20060102T150405.000Z.db
//   - heard-backup-20060102T150405.000Z-<positive-integer>.db
// Custom-named files (e.g. heard-backup-important-manual.db) return ok=false and are
// never listed as managed snapshots or deleted by rotation.
func parseManagedBackupFilename(name string) (time.Time, int, bool) {
	if !strings.HasPrefix(name, backupFilePrefix) || !strings.HasSuffix(name, backupFileSuffix) {
		return time.Time{}, 0, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(name, backupFilePrefix), backupFileSuffix)
	tsLen := len(backupTimestampFmt)
	if len(body) < tsLen {
		return time.Time{}, 0, false
	}
	tsPart := body[:tsLen]
	seq := 0
	if len(body) > tsLen {
		if body[tsLen] != '-' {
			return time.Time{}, 0, false
		}
		seqPart := body[tsLen+1:]
		if len(seqPart) == 0 || seqPart[0] < '1' || seqPart[0] > '9' {
			return time.Time{}, 0, false
		}
		for i := 1; i < len(seqPart); i++ {
			if seqPart[i] < '0' || seqPart[i] > '9' {
				return time.Time{}, 0, false
			}
		}
		n, err := strconv.Atoi(seqPart)
		if err != nil || n <= 0 {
			return time.Time{}, 0, false
		}
		seq = n
	}
	t, err := time.Parse(backupTimestampFmt, tsPart)
	if err != nil {
		return time.Time{}, 0, false
	}
	utc := t.UTC()
	if utc.Format(backupTimestampFmt) != tsPart {
		return time.Time{}, 0, false
	}
	return utc, seq, true
}

func rotateBackups(absDir string, keepCount int) (pruned int, remaining int, err error) {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	type item struct {
		name      string
		createdAt time.Time
		seq       int
	}
	var items []item
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		createdAt, seq, ok := parseManagedBackupFilename(name)
		if !ok {
			continue
		}
		linfo, lerr := os.Lstat(filepath.Join(absDir, name))
		if lerr != nil || linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
			continue
		}
		items = append(items, item{
			name:      name,
			createdAt: createdAt,
			seq:       seq,
		})
	}
	slices.SortFunc(items, func(a, b item) int {
		if c := b.createdAt.Compare(a.createdAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.seq, a.seq); c != 0 {
			return c
		}
		return cmp.Compare(b.name, a.name)
	})

	if keepCount <= 0 || len(items) <= keepCount {
		return 0, len(items), nil
	}

	root, err := os.OpenRoot(absDir)
	if err != nil {
		return 0, len(items), err
	}
	defer root.Close()

	for _, old := range items[keepCount:] {
		if rmErr := root.Remove(old.name); rmErr == nil || errors.Is(rmErr, os.ErrNotExist) {
			pruned++
		}
	}
	return pruned, len(items) - pruned, nil
}

func (s *Service) DefaultBackupKeepCount() int {
	if s.storageCfg.configured {
		return s.storageCfg.BackupKeepCount
	}
	return defaultBackupKeepCnt
}

type StorageMaintenanceConfig struct {
	ArchiveDir              string
	PruneNoiseAfterDays     int
	PruneDuplicatesAfterDay int
	PruneCheckInterval      time.Duration
	BackupDir               string
	BackupInterval          time.Duration
	BackupKeepCount         int
	Logger                  *slog.Logger
}

// RunScheduledPruneOnce executes one pass of age-based pruning for configured categories.
func (s *Service) RunScheduledPruneOnce(ctx context.Context, archiveDir string, noiseAfterDays, duplicatesAfterDays int) (PruneStorageOutput, error) {
	var total PruneStorageOutput
	if noiseAfterDays > 0 {
		res, err := s.PruneStorage(ctx, archiveDir, PruneStorageInput{
			Categories:    []string{db.StorageCategoryMediaOrNoise},
			OlderThanDays: noiseAfterDays,
		})
		if err != nil {
			return total, err
		}
		total.Categories = append(total.Categories, db.StorageCategoryMediaOrNoise)
		total.SessionsPruned += res.SessionsPruned
		total.FilesDeleted += res.FilesDeleted
		total.BytesFreed += res.BytesFreed
		total.FilesSkipped += res.FilesSkipped
	}
	if duplicatesAfterDays > 0 {
		res, err := s.PruneStorage(ctx, archiveDir, PruneStorageInput{
			Categories:    []string{db.StorageCategoryFoldedDuplicate},
			OlderThanDays: duplicatesAfterDays,
		})
		if err != nil {
			return total, err
		}
		total.Categories = append(total.Categories, db.StorageCategoryFoldedDuplicate)
		total.SessionsPruned += res.SessionsPruned
		total.FilesDeleted += res.FilesDeleted
		total.BytesFreed += res.BytesFreed
		total.FilesSkipped += res.FilesSkipped
	}
	return total, nil
}

// RunStorageMaintenance runs optional scheduled audio pruning and SQLite hot backups until ctx is cancelled.
func (s *Service) RunStorageMaintenance(ctx context.Context, cfg StorageMaintenanceConfig) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	pruneEnabled := cfg.PruneNoiseAfterDays > 0 || cfg.PruneDuplicatesAfterDay > 0
	backupEnabled := cfg.BackupInterval > 0
	if !pruneEnabled && !backupEnabled {
		return
	}

	var pruneCh <-chan time.Time
	if pruneEnabled {
		interval := cfg.PruneCheckInterval
		if interval <= 0 {
			interval = time.Hour
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		pruneCh = t.C
	}

	var backupCh <-chan time.Time
	if backupEnabled {
		t := time.NewTicker(cfg.BackupInterval)
		defer t.Stop()
		backupCh = t.C
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-pruneCh:
			res, err := s.RunScheduledPruneOnce(ctx, cfg.ArchiveDir, cfg.PruneNoiseAfterDays, cfg.PruneDuplicatesAfterDay)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.Warn("scheduled storage prune failed", "err", err)
			} else if res.SessionsPruned > 0 || res.FilesDeleted > 0 {
				logger.Info("scheduled storage prune completed",
					"sessions_pruned", res.SessionsPruned,
					"files_deleted", res.FilesDeleted,
					"bytes_freed", res.BytesFreed,
				)
			}
		case <-backupCh:
			res, err := s.CreateBackup(ctx, cfg.BackupDir, cfg.BackupKeepCount)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.Warn("scheduled sqlite hot backup failed", "err", err)
			} else {
				logger.Info("scheduled sqlite hot backup completed",
					"filename", res.Backup.Filename,
					"bytes", res.Backup.ByteSize,
					"pruned_old_backups", res.PrunedOldBackups,
					"total_backups", res.TotalBackups,
				)
			}
		}
	}
}
