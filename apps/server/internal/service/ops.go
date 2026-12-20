package service

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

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
		var prevKind string
		if err := tx.QueryRowContext(ctx, `SELECT kind FROM sessions WHERE id = ?`, sessionID).Scan(&prevKind); err != nil {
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
		if s.voiceprintEnabled() {
			vpModelID := s.voiceprintModelID()
			promotedModels, err := db.PromoteSpeakerEmbeddingTx(ctx, tx, sessionID, speakerLabel, speakerID, vpModelID, s.maxSamplesPerSpeaker())
			if err != nil {
				return err
			}
			if len(promotedModels) > 0 {
				retroCreated, err = voiceprint.RunRetroactiveMatchTx(ctx, tx, vpModelID, s.vp.Thresholds, nowStr)
				if err != nil {
					return err
				}
			}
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
	JobID          string `json:"job_id"`
	SessionID      string `json:"session_id"`
	AssetID        string `json:"asset_id"`
	RawRecordingID string `json:"raw_recording_id,omitempty"`
	JobType        string `json:"job_type"`
	Status         string `json:"status"`
	Stage          string `json:"stage"`
	FailedStage    string `json:"failed_stage,omitempty"`
	Attempts       int    `json:"attempts"`
	MaxAttempts    int    `json:"max_attempts"`
	NextRetryAt    string `json:"next_retry_at,omitempty"`
	LastError      string `json:"last_error,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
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
	LatestJobID          string `json:"latest_job_id,omitempty"`
	LatestJobStatus      string `json:"latest_job_status,omitempty"`
	LatestJobStage       string `json:"latest_job_stage,omitempty"`
	LatestJobFailedStage string `json:"latest_job_failed_stage,omitempty"`
	LatestJobError       string `json:"latest_job_error,omitempty"`
	CreatedAt            string `json:"created_at"`
	UpdatedAt            string `json:"updated_at"`
}

type ListRawRecordingsInput struct {
	Status string
	Limit  int
}

func (s *Service) ListRawRecordings(ctx context.Context, in ListRawRecordingsInput) ([]RawRecordingItem, error) {
	rows, err := s.store.ListRawRecordings(ctx, in.Status, in.Limit)
	if err != nil {
		if valErr, ok := errors.AsType[*db.ValidationError](err); ok {
			return nil, &ValidationError{Msg: valErr.Msg}
		}
		return nil, fmt.Errorf("list raw recordings: %w", err)
	}
	out := make([]RawRecordingItem, len(rows))
	for i, r := range rows {
		doneEmpty := r.Status == "done" && r.EpisodeCount == 0
		effStatus := r.Status
		if doneEmpty {
			effStatus = "done_empty"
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
