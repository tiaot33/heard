package db

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"uuid"
)

const leaseTimeLayout = "2006-01-02T15:04:05.000000000Z"

var (
	ErrLeaseLost            = errors.New("job lease lost")
	ErrAssetSuperseded      = errors.New("audio asset superseded by primary recording")
	ErrSessionSnapshotStale = errors.New("session transcript snapshot stale")
	ErrSpeakerSnapshotStale = errors.New("session speaker snapshot stale")
)

type AudioAsset struct {
	ID               string
	SessionID        string
	SessionClientID  string
	ChunkIndex       int
	IsFinalChunk     bool
	Role             string
	ASRDone          bool
	ASRTracksDone    string
	CorrectionDone   bool
	SourceType       string
	SourceApp        string
	DeviceName       string
	ChannelLayout    string
	SampleRateHz     int
	Codec            string
	StartedAt        string
	EndedAt          string
	DurationMs       int64
	SHA256           string
	ArchiveSHA256    string
	ByteSize         int64
	StoragePath      string
	OriginalFilename string
	MetaJSON         string
	SourceOffsetMs   int64
	SourceEndMs      int64
	ActiveSpansJSON  string
	RawRecordingID   string
	CreatedAt        string
}

type Session struct {
	ID                   string
	SessionClientID      string
	Title                string
	Kind                 string
	SourceRecordingID    string
	SourceType           string
	SourceApp            string
	DeviceName           string
	StartedAt            string
	EndedAt              string
	DurationMs           int64
	PrimaryAssetID       string
	Status               string
	Summary              string
	KeyConclusionsJSON   string
	TagsJSON             string
	StatsJSON            string
	DuplicateOfSessionID string
	DedupDismissed       bool
	ASRProvider           string
	CorrectionMode        string
	RefinementSummaryJSON string
	SelfParticipated      bool
	CreatedAt             string
	UpdatedAt             string
}

type RawRecording struct {
	ID               string
	SHA256           string
	ArchiveSHA256    string
	StoragePath      string
	ByteSize         int64
	OriginalFilename string
	SourceType       string
	SourceApp        string
	DeviceName       string
	ChannelLayout    string
	SampleRateHz     int
	Codec            string
	StartedAt        string
	EndedAt          string
	DurationMs       int64
	TitleHint        string
	TagsJSON         string
	MetaJSON         string
	ExternalSource   string
	ExternalID       string
	TimestampTrusted bool
	Status           string
	EpisodeCount     int
	AudioPruned      bool
	CreatedAt        string
	UpdatedAt        string
}

type SlicedEpisodeInsert struct {
	Title           string
	Kind            string
	StartedAt       string
	EndedAt         string
	DurationMs      int64
	SourceOffsetMs  int64
	SourceEndMs     int64
	ActiveSpansJSON string
}

type SliceCompletion struct {
	JobID          string
	LeaseToken     string
	RawRecordingID string
	RawDurationMs  int64
	RawEndedAt     string
	Episodes       []SlicedEpisodeInsert
	Now            time.Time
}

const (
	RefinementKindNone           = ""
	RefinementKindRewrite        = "rewrite"
	RefinementKindSpeakerFixed   = "speaker_fixed"
	RefinementKindRewriteSpeaker = "rewrite_speaker"
	RefinementKindSplit          = "split"
	RefinementKindManualSpeaker  = "manual_speaker"
	RefinementKindManualSplit    = "manual_split"
)

func IsValidRefinementKind(kind string) bool {
	switch kind {
	case RefinementKindNone,
		RefinementKindRewrite,
		RefinementKindSpeakerFixed,
		RefinementKindRewriteSpeaker,
		RefinementKindSplit,
		RefinementKindManualSpeaker,
		RefinementKindManualSplit:
		return true
	default:
		return false
	}
}

type RefinementSummary struct {
	Rewritten     int `json:"rewritten"`
	SplitSources  int `json:"split_sources"`
	SplitSegments int `json:"split_segments"`
	SpeakerFixed  int `json:"speaker_fixed"`
	Dropped       int `json:"dropped"`
}

type AssetRefinedSegments struct {
	AssetID  string
	Segments []TranscriptSegment
	MarkDone bool
	// AllocatedNewLabels optionally lists newly minted canonical speaker labels
	// (from spk_new_* during audio refinement) so ReplaceSessionAssetsRefinedSegments
	// can atomically remap any label that collided with a concurrent human
	// confirmation inside the same SQLite write transaction.
	AllocatedNewLabels []string
}

type RestoreSessionRawResult struct {
	SessionID              string
	RestoredFromRaw        bool
	SegmentCount           int
	SelfParticipated       bool
	DetachedVerifiedCount  int
	RemovedUnconfirmedTags []string
}

type TranscriptSegment struct {
	ID            int64
	SessionID     string
	AssetID       string
	Seq           int
	SpeakerLabel  string
	Channel       string
	StartMs       int64
	EndMs         int64
	Text          string
	CorrectedText string
	Confidence    float64
	// WordsJSON optionally holds JSON-encoded word-level timestamps strictly bound
	// to raw Text (never back-mapped onto CorrectedText). Default list queries omit
	// this column; use ListTranscriptSegmentsWithWords when word timestamps are needed.
	WordsJSON      string
	SourceRawID    int64
	RefinementKind string
	ManualEdited   bool
	CreatedAt      string
}

func (s TranscriptSegment) EffectiveText() string {
	return cmp.Or(s.CorrectedText, s.Text)
}

type SemanticChunk struct {
	ID                string
	SessionID         string
	ChunkIndex        int
	StartMs           int64
	EndMs             int64
	SpeakerLabelsJSON string
	Text              string
	EmbeddingModel    string
	EmbeddingDim      int
	EmbeddingBlob     []byte
	CreatedAt         string
}

type SessionSpeaker struct {
	SessionID        string
	SpeakerLabel     string
	SpeakerID        string
	DisplayName      string
	IsSelf           bool
	TalkDurationMs   int64
	TurnCount        int
	TalkRatio        float64
	ResolutionSource string
	Confidence       float64
	ConfirmedAt      string
	UpdatedAt        string
}

type EditDraft struct {
	ID           string
	SessionID    string
	EditType     string
	PayloadJSON  string
	DiffPreview  string
	Reason       string
	Status       string
	Source       string
	BaseSnapshot string
	CreatedAt    string
	ReviewedAt   string
}

type SessionTranscriptSnapshot struct {
	Session        Session
	Segments       []TranscriptSegment
	AllPrimaryDone bool
	SnapshotHash   string
}

type PipelineCompletion struct {
	JobID                       string
	LeaseToken                  string
	SessionID                   string
	ExpectedSnapshotHash        string
	ExpectedSpeakerSnapshotHash string
	Chunks                      []SemanticChunk
	Speakers                    []SessionSpeaker
	Drafts                      []EditDraft
	ReplacePipelineDrafts       bool
	RequireCorrection           bool
	UpdateSummary               bool
	UpdateKind                  bool
	Kind                        string
	DurationMs                  int64
	Summary                     string
	KeyConclusionsJSON          string
	NewTags                     []string
	StatsJSON                   string
	ResetVoiceprint             bool
	SupersedeStaleVoiceprint    bool
	EnqueueVoiceprint           bool
	Now                         time.Time
}

type PipelineCompletionResult struct {
	VoiceprintReset ResetSessionVoiceprintResult
}

type ownedJob struct {
	jobType        string
	sessionID      string
	assetID        string
	rawRecordingID string
	assetRole      string
	assetSessionID string
}

func FormatTimestamp(t time.Time) string {
	return t.UTC().Format(leaseTimeLayout)
}

func parseTimestamp(raw string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

func (s *Store) ClaimNextJob(ctx context.Context, now time.Time, leaseTTL time.Duration) (Job, bool, error) {
	return s.ClaimNextJobOfTypes(ctx, now, leaseTTL, []string{"slice", "transcribe", "rerun_correct", "rerun_summarize", "rerun_embed", "voiceprint"})
}

func (s *Store) ClaimNextSliceJob(ctx context.Context, now time.Time, leaseTTL time.Duration) (Job, bool, error) {
	return s.ClaimNextJobOfTypes(ctx, now, leaseTTL, []string{"slice"})
}

func IsStageRerunJobType(jobType string) bool {
	switch strings.TrimSpace(jobType) {
	case "rerun_correct", "rerun_summarize", "rerun_embed":
		return true
	default:
		return false
	}
}

func buildJobTypeClause(jobTypes []string) (string, bool) {
	allowed := map[string]bool{
		"slice":           true,
		"transcribe":      true,
		"rerun_correct":   true,
		"rerun_summarize": true,
		"rerun_embed":     true,
		"voiceprint":      true,
	}
	var quoted []string
	seen := make(map[string]bool, len(jobTypes))
	for _, jt := range jobTypes {
		t := strings.TrimSpace(jt)
		if !allowed[t] || seen[t] {
			continue
		}
		seen[t] = true
		quoted = append(quoted, "'"+t+"'")
	}
	if len(quoted) == 0 {
		return "", false
	}
	return "j.job_type IN (" + strings.Join(quoted, ", ") + ")", true
}

func (s *Store) ClaimNextJobOfTypes(ctx context.Context, now time.Time, leaseTTL time.Duration, jobTypes []string) (Job, bool, error) {
	jobTypeClause, ok := buildJobTypeClause(jobTypes)
	if !ok {
		return Job{}, false, nil
	}

	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	leaseUntilStr := FormatTimestamp(nowUTC.Add(leaseTTL))

	var (
		job     Job
		claimed bool
	)

	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		if err := failExhaustedExpiredJobs(ctx, tx, nowUTC, nowStr, jobTypeClause); err != nil {
			return err
		}

		// Keep voiceprint jobs behind core pipeline work, then prioritize fresh jobs
		// (attempts + defer_count == 0) and fewer-retried jobs over repeatedly failed/deferred
		// ones so poison jobs from the same slice batch cannot starve fresh recordings.
		rows, err := tx.QueryContext(ctx, `
			SELECT j.id, COALESCE(j.session_id, ''), COALESCE(j.asset_id, ''), COALESCE(j.raw_recording_id, ''),
			       j.job_type, j.status, j.stage, j.failed_stage,
			       j.attempts, j.max_attempts, j.lease_until, j.last_error, j.created_at, j.updated_at,
			       COALESCE(a.role, ''), COALESCE(a.session_id, '')
			FROM jobs j
			LEFT JOIN audio_assets a ON a.id = j.asset_id
			WHERE `+jobTypeClause+`
			  AND (
			      (j.status = 'queued' AND (j.lease_until IS NULL OR unixepoch(j.lease_until, 'subsec') <= unixepoch(?, 'subsec') + 1))
			      OR
			      (j.status = 'processing' AND j.lease_until IS NOT NULL AND unixepoch(j.lease_until, 'subsec') <= unixepoch(?, 'subsec') + 1)
			  )
			ORDER BY CASE WHEN j.job_type = 'voiceprint' THEN 1 ELSE 0 END ASC,
			         (j.attempts + j.defer_count) ASC,
			         j.created_at ASC,
			         j.id ASC
		`, nowStr, nowStr)
		if err != nil {
			return fmt.Errorf("select runnable jobs: %w", err)
		}

		var (
			found          bool
			assetRole      string
			assetSessionID string
		)
		for rows.Next() {
			var (
				cand       Job
				leaseUntil sql.NullString
				role       string
				aSessID    string
			)
			if err := rows.Scan(
				&cand.ID, &cand.SessionID, &cand.AssetID, &cand.RawRecordingID,
				&cand.JobType, &cand.Status, &cand.Stage, &cand.FailedStage,
				&cand.Attempts, &cand.MaxAttempts, &leaseUntil, &cand.LastError, &cand.CreatedAt, &cand.UpdatedAt,
				&role, &aSessID,
			); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan runnable job: %w", err)
			}
			if !isJobClaimableAt(cand.Status, leaseUntil, nowUTC) {
				continue
			}
			job = cand
			assetRole = role
			assetSessionID = aSessID
			found = true
			break
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate runnable jobs: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close runnable jobs: %w", err)
		}
		if !found {
			return nil
		}

		job.Attempts++
		job.Status = "processing"
		job.LeaseUntil = leaseUntilStr
		job.LeaseToken = uuid.NewV7().String()
		job.UpdatedAt = nowStr

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'processing',
			    attempts = ?,
			    lease_until = ?,
			    lease_token = ?,
			    updated_at = ?
			WHERE id = ?
		`, job.Attempts, leaseUntilStr, job.LeaseToken, nowStr, job.ID)
		if err != nil {
			return fmt.Errorf("claim job %s: %w", job.ID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}

		if job.JobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'processing', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, job.RawRecordingID); err != nil {
				return fmt.Errorf("mark raw recording %s processing: %w", job.RawRecordingID, err)
			}
		} else if job.JobType == "transcribe" && assetRole == "primary" && assetSessionID == job.SessionID {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET status = 'processing', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, job.SessionID); err != nil {
				return fmt.Errorf("mark session %s processing: %w", job.SessionID, err)
			}
		}

		claimed = true
		return nil
	})
	if err != nil {
		return Job{}, false, err
	}
	return job, claimed, nil
}

func isJobClaimableAt(status string, leaseUntil sql.NullString, now time.Time) bool {
	if status == "queued" {
		if !leaseUntil.Valid || strings.TrimSpace(leaseUntil.String) == "" {
			return true
		}
		t, ok := parseTimestamp(leaseUntil.String)
		return ok && !t.After(now)
	}
	if status == "processing" {
		if !leaseUntil.Valid || strings.TrimSpace(leaseUntil.String) == "" {
			return false
		}
		t, ok := parseTimestamp(leaseUntil.String)
		return ok && !t.After(now)
	}
	return false
}

func failExhaustedExpiredJobs(ctx context.Context, tx *sql.Tx, now time.Time, nowStr, jobTypeClause string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT j.id, j.job_type, COALESCE(j.session_id, ''), COALESCE(j.raw_recording_id, ''),
		       j.lease_until, COALESCE(a.role, ''), COALESCE(a.session_id, '')
		FROM jobs j
		LEFT JOIN audio_assets a ON a.id = j.asset_id
		WHERE `+jobTypeClause+`
		  AND j.status = 'processing'
		  AND j.lease_until IS NOT NULL
		  AND unixepoch(j.lease_until, 'subsec') <= unixepoch(?, 'subsec') + 1
		  AND j.attempts >= j.max_attempts
	`, nowStr)
	if err != nil {
		return fmt.Errorf("query exhausted expired jobs: %w", err)
	}
	type expiredJob struct {
		id             string
		jobType        string
		sessionID      string
		rawRecordingID string
		assetRole      string
		assetSessionID string
	}
	var expired []expiredJob
	for rows.Next() {
		var (
			ej         expiredJob
			leaseUntil sql.NullString
		)
		if err := rows.Scan(&ej.id, &ej.jobType, &ej.sessionID, &ej.rawRecordingID, &leaseUntil, &ej.assetRole, &ej.assetSessionID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan exhausted expired job: %w", err)
		}
		if !isJobClaimableAt("processing", leaseUntil, now) {
			continue
		}
		expired = append(expired, ej)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate exhausted expired jobs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close exhausted expired jobs: %w", err)
	}

	for _, ej := range expired {
		if ej.jobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE jobs
				SET status = 'failed',
				    failed_stage = CASE WHEN stage NOT IN ('', 'failed') THEN stage ELSE failed_stage END,
				    stage = 'failed',
				    lease_until = NULL,
				    lease_token = '',
				    last_error = CASE WHEN last_error != '' THEN last_error ELSE 'lease expired after max attempts' END,
				    updated_at = ?
				WHERE id = ?
			`, nowStr, ej.id); err != nil {
				return fmt.Errorf("fail exhausted slice job %s: %w", ej.id, err)
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'failed', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, ej.rawRecordingID); err != nil {
				return fmt.Errorf("fail raw recording %s for exhausted job: %w", ej.rawRecordingID, err)
			}
			continue
		}
		if ej.jobType == "voiceprint" || IsStageRerunJobType(ej.jobType) {
			if _, err := tx.ExecContext(ctx, `
				UPDATE jobs
				SET status = 'failed',
				    failed_stage = CASE WHEN stage NOT IN ('', 'failed') THEN stage ELSE failed_stage END,
				    stage = 'failed',
				    lease_until = NULL,
				    lease_token = '',
				    last_error = CASE WHEN last_error != '' THEN last_error ELSE 'lease expired after max attempts' END,
				    updated_at = ?
				WHERE id = ?
			`, nowStr, ej.id); err != nil {
				return fmt.Errorf("fail exhausted %s job %s: %w", ej.jobType, ej.id, err)
			}
			continue
		}
		if ej.assetRole != "primary" || ej.assetSessionID != ej.sessionID {
			if _, err := tx.ExecContext(ctx, `
				UPDATE jobs
				SET status = 'done',
				    stage = 'superseded',
				    lease_until = NULL,
				    lease_token = '',
				    last_error = '',
				    updated_at = ?
				WHERE id = ?
			`, nowStr, ej.id); err != nil {
				return fmt.Errorf("settle superseded expired job %s: %w", ej.id, err)
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'failed',
			    failed_stage = CASE WHEN stage NOT IN ('', 'failed') THEN stage ELSE failed_stage END,
			    stage = 'failed',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = CASE WHEN last_error != '' THEN last_error ELSE 'lease expired after max attempts' END,
			    updated_at = ?
			WHERE id = ?
		`, nowStr, ej.id); err != nil {
			return fmt.Errorf("fail exhausted job %s: %w", ej.id, err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'failed', updated_at = ?
			WHERE id = ? AND status != 'done'
		`, nowStr, ej.sessionID); err != nil {
			return fmt.Errorf("fail session %s for exhausted job: %w", ej.sessionID, err)
		}
		if err := ReconcileSessionDuplicatesTx(ctx, tx, ej.sessionID, nowStr); err != nil {
			return fmt.Errorf("reconcile duplicates after failing session %s: %w", ej.sessionID, err)
		}
	}
	return nil
}

func assertJobOwnedTx(ctx context.Context, tx *sql.Tx, jobID, leaseToken string, now time.Time) (ownedJob, error) {
	if strings.TrimSpace(leaseToken) == "" {
		return ownedJob{}, ErrLeaseLost
	}
	var (
		owned      ownedJob
		leaseUntil sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT j.job_type, COALESCE(j.session_id, ''), COALESCE(j.asset_id, ''), COALESCE(j.raw_recording_id, ''),
		       j.lease_until, COALESCE(a.role, ''), COALESCE(a.session_id, '')
		FROM jobs j
		LEFT JOIN audio_assets a ON a.id = j.asset_id
		WHERE j.id = ? AND j.status = 'processing' AND j.lease_token = ?
	`, jobID, leaseToken).Scan(
		&owned.jobType, &owned.sessionID, &owned.assetID, &owned.rawRecordingID,
		&leaseUntil, &owned.assetRole, &owned.assetSessionID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ownedJob{}, ErrLeaseLost
	}
	if err != nil {
		return ownedJob{}, err
	}
	if !leaseUntil.Valid {
		return ownedJob{}, ErrLeaseLost
	}
	leaseTime, ok := parseTimestamp(leaseUntil.String)
	if !ok || !leaseTime.After(now.UTC()) {
		return ownedJob{}, ErrLeaseLost
	}
	return owned, nil
}

func assertPrimaryAsset(owned ownedJob) error {
	if owned.assetRole != "primary" || owned.assetSessionID != owned.sessionID {
		return ErrAssetSuperseded
	}
	return nil
}

func txNow(nowUTC, enteredAt time.Time) time.Time {
	return nowUTC.Add(time.Since(enteredAt))
}

func (s *Store) RenewJobLease(ctx context.Context, jobID, leaseToken string, now time.Time, leaseTTL time.Duration) error {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow); err != nil {
			return err
		}
		nowStr := FormatTimestamp(curNow)
		leaseUntilStr := FormatTimestamp(curNow.Add(leaseTTL))
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET lease_until = ?, updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, leaseUntilStr, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("renew job lease: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) UpdateJobStage(ctx context.Context, jobID, leaseToken, stage string, now time.Time) error {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" {
			if err := assertPrimaryAsset(owned); err != nil {
				return err
			}
		}
		nowStr := FormatTimestamp(curNow)
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET stage = ?, updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, stage, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("update job stage %q: %w", stage, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) RequeueJob(ctx context.Context, jobID, leaseToken string, retryAt time.Time, lastErr string, now time.Time) error {
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	retryAtStr := FormatTimestamp(retryAt)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, nowUTC)
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" && (owned.assetRole != "primary" || owned.assetSessionID != owned.sessionID) {
			return settleSupersededJobTx(ctx, tx, jobID, leaseToken, nowStr)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    lease_until = ?,
			    lease_token = '',
			    last_error = ?,
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, retryAtStr, lastErr, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("requeue job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if owned.jobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'queued', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, owned.rawRecordingID); err != nil {
				return fmt.Errorf("sync raw recording status: %w", err)
			}
			return nil
		}
		if owned.jobType == "voiceprint" || IsStageRerunJobType(owned.jobType) {
			return nil
		}
		return syncPendingSessionStatusTx(ctx, tx, owned.sessionID, jobID, nowStr)
	})
}

// DeferJob requeues a job after a transient compute-backend offline/busy/unreachable
// error without burning its permanent-failure attempts counter. Instead it
// increments defer_count and schedules the next attempt via computeRetryAt.
func (s *Store) DeferJob(ctx context.Context, jobID, leaseToken, lastErr string, now time.Time, computeRetryAt func(deferCount int) time.Time) (int, time.Time, error) {
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	var (
		nextDefer int
		retryAt   time.Time
	)
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, nowUTC)
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" && (owned.assetRole != "primary" || owned.assetSessionID != owned.sessionID) {
			return settleSupersededJobTx(ctx, tx, jobID, leaseToken, nowStr)
		}
		var curDefer int
		if err := tx.QueryRowContext(ctx, `SELECT defer_count FROM jobs WHERE id = ?`, jobID).Scan(&curDefer); err != nil {
			return fmt.Errorf("load job defer_count: %w", err)
		}
		nextDefer = curDefer + 1
		if computeRetryAt != nil {
			retryAt = computeRetryAt(nextDefer).UTC()
		} else {
			retryAt = nowUTC
		}
		retryAtStr := FormatTimestamp(retryAt)

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    attempts = MAX(0, attempts - 1),
			    defer_count = ?,
			    lease_until = ?,
			    lease_token = '',
			    last_error = ?,
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nextDefer, retryAtStr, lastErr, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("defer job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if owned.jobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'queued', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, owned.rawRecordingID); err != nil {
				return fmt.Errorf("sync raw recording status on defer: %w", err)
			}
			return nil
		}
		if owned.jobType == "voiceprint" {
			return nil
		}
		return syncPendingSessionStatusTx(ctx, tx, owned.sessionID, jobID, nowStr)
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	return nextDefer, retryAt, nil
}

// WakeDeferredJobs clears future backoff timestamps on queued jobs so workers
// claim them immediately when a compute backend transitions Offline -> Online.
func (s *Store) WakeDeferredJobs(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	var woken int64
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET lease_until = NULL,
			    defer_count = 0,
			    updated_at = ?
			WHERE status = 'queued'
			  AND (lease_until IS NOT NULL OR defer_count > 0)
		`, nowStr)
		if err != nil {
			return fmt.Errorf("wake deferred jobs: %w", err)
		}
		woken, _ = res.RowsAffected()
		return nil
	})
	return woken, err
}

// WakeLocalInferJobsOnResume clears future backoff timestamps on deferred queued
// jobs and, when transitioning out of a paused state (wasPaused == true), counts
// all runnable queued transcribe jobs released for immediate execution.
func (s *Store) WakeLocalInferJobsOnResume(ctx context.Context, wasPaused bool, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())
	var woken int64
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET lease_until = NULL,
			    defer_count = 0,
			    updated_at = ?
			WHERE status = 'queued'
			  AND (lease_until IS NOT NULL OR defer_count > 0)
		`, nowStr)
		if err != nil {
			return fmt.Errorf("wake deferred jobs on local_infer resume: %w", err)
		}
		wokenDeferred, _ := res.RowsAffected()
		woken = wokenDeferred
		if wasPaused {
			var queuedTranscribe int64
			if err := tx.QueryRowContext(ctx, `
				SELECT COUNT(*)
				FROM jobs
				WHERE status = 'queued' AND job_type = 'transcribe'
			`).Scan(&queuedTranscribe); err != nil {
				return fmt.Errorf("count queued transcribe jobs on local_infer resume: %w", err)
			}
			woken = max(wokenDeferred, queuedTranscribe)
		}
		return nil
	})
	return int(woken), err
}

// ReleaseJobOnPause atomically returns an active processing lease to 'queued'
// without burning attempts when local_infer is paused with abort_in_flight=true.
// If the lease was already completed, expired, or cancelled via CancelJob, it
// returns (false, nil) without mutating the terminal row.
func (s *Store) ReleaseJobOnPause(ctx context.Context, jobID, leaseToken string, now time.Time) (bool, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	var released bool
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, nowUTC)
		if err != nil {
			if errors.Is(err, ErrLeaseLost) {
				return nil
			}
			return err
		}
		if owned.jobType == "transcribe" && (owned.assetRole != "primary" || owned.assetSessionID != owned.sessionID) {
			if err := settleSupersededJobTx(ctx, tx, jobID, leaseToken, nowStr); err != nil && !errors.Is(err, ErrLeaseLost) {
				return err
			}
			return nil
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    stage = 'queued',
			    lease_until = NULL,
			    lease_token = '',
			    attempts = MAX(0, attempts - 1),
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("release job on pause: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		released = true
		if owned.jobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'queued', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, owned.rawRecordingID); err != nil {
				return fmt.Errorf("sync raw recording status on pause: %w", err)
			}
			return nil
		}
		if owned.jobType == "voiceprint" || IsStageRerunJobType(owned.jobType) {
			return nil
		}
		return syncPendingSessionStatusTx(ctx, tx, owned.sessionID, jobID, nowStr)
	})
	return released, err
}

func (s *Store) ReleaseJobOnShutdown(ctx context.Context, jobID, leaseToken string, now time.Time) error {
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, nowUTC)
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" && (owned.assetRole != "primary" || owned.assetSessionID != owned.sessionID) {
			return settleSupersededJobTx(ctx, tx, jobID, leaseToken, nowStr)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'queued',
			    lease_until = NULL,
			    lease_token = '',
			    attempts = MAX(0, attempts - 1),
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("release job on shutdown: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if owned.jobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'queued', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, owned.rawRecordingID); err != nil {
				return fmt.Errorf("sync raw recording status on shutdown: %w", err)
			}
			return nil
		}
		if owned.jobType == "voiceprint" || IsStageRerunJobType(owned.jobType) {
			return nil
		}
		return syncPendingSessionStatusTx(ctx, tx, owned.sessionID, jobID, nowStr)
	})
}

func (s *Store) FailJob(ctx context.Context, jobID, leaseToken, lastErr string, now time.Time) error {
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, nowUTC)
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" && (owned.assetRole != "primary" || owned.assetSessionID != owned.sessionID) {
			return settleSupersededJobTx(ctx, tx, jobID, leaseToken, nowStr)
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'failed',
			    failed_stage = CASE WHEN stage NOT IN ('', 'failed') THEN stage ELSE failed_stage END,
			    stage = 'failed',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = ?,
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, lastErr, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("fail job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if owned.jobType == "slice" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE raw_recordings
				SET status = 'failed', updated_at = ?
				WHERE id = ? AND status != 'done'
			`, nowStr, owned.rawRecordingID); err != nil {
				return fmt.Errorf("fail raw recording: %w", err)
			}
			return nil
		}
		if owned.jobType == "voiceprint" || IsStageRerunJobType(owned.jobType) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'failed', updated_at = ?
			WHERE id = ? AND status != 'done'
		`, nowStr, owned.sessionID); err != nil {
			return fmt.Errorf("fail session: %w", err)
		}
		if err := ReconcileSessionDuplicatesTx(ctx, tx, owned.sessionID, nowStr); err != nil {
			return fmt.Errorf("reconcile duplicates after failing session %s: %w", owned.sessionID, err)
		}
		return nil
	})
}

func (s *Store) SettleSupersededJob(ctx context.Context, jobID, leaseToken string, now time.Time) error {
	nowUTC := now.UTC()
	nowStr := FormatTimestamp(nowUTC)
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, nowUTC); err != nil {
			return err
		}
		return settleSupersededJobTx(ctx, tx, jobID, leaseToken, nowStr)
	})
}

func settleSupersededJobTx(ctx context.Context, tx *sql.Tx, jobID, leaseToken, nowStr string) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE jobs
		SET status = 'done',
		    stage = 'superseded',
		    lease_until = NULL,
		    lease_token = '',
		    last_error = '',
		    updated_at = ?
		WHERE id = ? AND status = 'processing' AND lease_token = ?
	`, nowStr, jobID, leaseToken)
	if err != nil {
		return fmt.Errorf("settle superseded job: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}
	return nil
}

func syncPendingSessionStatusTx(ctx context.Context, tx *sql.Tx, sessionID, excludeJobID, nowStr string) error {
	var otherProcessing bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM jobs j
			JOIN audio_assets a ON a.id = j.asset_id
			WHERE j.session_id = ?
			  AND j.id != ?
			  AND j.job_type = 'transcribe'
			  AND a.role = 'primary'
			  AND j.status = 'processing'
		)
	`, sessionID, excludeJobID).Scan(&otherProcessing); err != nil {
		return fmt.Errorf("check other processing jobs: %w", err)
	}
	targetStatus := "queued"
	if otherProcessing {
		targetStatus = "processing"
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET status = ?, updated_at = ?
		WHERE id = ? AND status != 'done'
	`, targetStatus, nowStr, sessionID); err != nil {
		return fmt.Errorf("sync session status: %w", err)
	}
	return nil
}

func (a AudioAsset) EffectiveArchiveSHA256() string {
	return cmp.Or(a.ArchiveSHA256, a.SHA256)
}

func (r RawRecording) EffectiveArchiveSHA256() string {
	return cmp.Or(r.ArchiveSHA256, r.SHA256)
}

func (s *Store) GetAudioAsset(ctx context.Context, assetID string) (AudioAsset, error) {
	var (
		a                 AudioAsset
		clientID          sql.NullString
		isFinalInt        int
		asrDoneInt        int
		correctionDoneInt int
	)
	err := s.reader.QueryRowContext(ctx, `
		SELECT id, session_id, session_client_id, chunk_index, is_final_chunk, role, asr_done, asr_tracks_done, correction_done,
		       source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
		       started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path,
		       original_filename, meta_json, source_offset_ms, source_end_ms, active_spans_json, raw_recording_id, created_at
		FROM audio_assets
		WHERE id = ?
	`, assetID).Scan(
		&a.ID, &a.SessionID, &clientID, &a.ChunkIndex, &isFinalInt, &a.Role, &asrDoneInt, &a.ASRTracksDone, &correctionDoneInt,
		&a.SourceType, &a.SourceApp, &a.DeviceName, &a.ChannelLayout, &a.SampleRateHz, &a.Codec,
		&a.StartedAt, &a.EndedAt, &a.DurationMs, &a.SHA256, &a.ArchiveSHA256, &a.ByteSize, &a.StoragePath,
		&a.OriginalFilename, &a.MetaJSON, &a.SourceOffsetMs, &a.SourceEndMs, &a.ActiveSpansJSON, &a.RawRecordingID, &a.CreatedAt,
	)
	if err != nil {
		return AudioAsset{}, err
	}
	if clientID.Valid {
		a.SessionClientID = clientID.String
	}
	a.IsFinalChunk = isFinalInt != 0
	a.ASRDone = asrDoneInt != 0
	a.CorrectionDone = correctionDoneInt != 0
	return a, nil
}

func (s *Store) ListSessionAudioAssets(ctx context.Context, sessionID string) ([]AudioAsset, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, session_client_id, chunk_index, is_final_chunk, role, asr_done, asr_tracks_done, correction_done,
		       source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
		       started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path,
		       original_filename, meta_json, source_offset_ms, source_end_ms, active_spans_json, raw_recording_id, created_at
		FROM audio_assets
		WHERE session_id = ?
		ORDER BY CASE WHEN role = 'primary' THEN 0 ELSE 1 END, chunk_index ASC, unixepoch(started_at, 'subsec') ASC, created_at ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list session audio assets: %w", err)
	}
	defer rows.Close()

	assets := []AudioAsset{}
	for rows.Next() {
		var (
			a                 AudioAsset
			clientID          sql.NullString
			isFinalInt        int
			asrDoneInt        int
			correctionDoneInt int
		)
		if err := rows.Scan(
			&a.ID, &a.SessionID, &clientID, &a.ChunkIndex, &isFinalInt, &a.Role, &asrDoneInt, &a.ASRTracksDone, &correctionDoneInt,
			&a.SourceType, &a.SourceApp, &a.DeviceName, &a.ChannelLayout, &a.SampleRateHz, &a.Codec,
			&a.StartedAt, &a.EndedAt, &a.DurationMs, &a.SHA256, &a.ArchiveSHA256, &a.ByteSize, &a.StoragePath,
			&a.OriginalFilename, &a.MetaJSON, &a.SourceOffsetMs, &a.SourceEndMs, &a.ActiveSpansJSON, &a.RawRecordingID, &a.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan session audio asset: %w", err)
		}
		if clientID.Valid {
			a.SessionClientID = clientID.String
		}
		a.IsFinalChunk = isFinalInt != 0
		a.ASRDone = asrDoneInt != 0
		a.CorrectionDone = correctionDoneInt != 0
		assets = append(assets, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate session audio assets: %w", err)
	}
	return assets, nil
}

func (s *Store) GetSession(ctx context.Context, sessionID string) (Session, error) {
	return scanSession(s.reader.QueryRowContext(ctx, `
		SELECT id, session_client_id, title, kind, source_recording_id, source_type, source_app, device_name,
		       started_at, ended_at, duration_ms, primary_asset_id, status,
		       summary, key_conclusions_json, tags_json, stats_json,
		       duplicate_of_session_id, dedup_dismissed,
		       asr_provider, correction_mode, refinement_summary_json, self_participated,
		       created_at, updated_at
		FROM sessions
		WHERE id = ?
	`, sessionID))
}

func getSessionTx(ctx context.Context, tx *sql.Tx, sessionID string) (Session, error) {
	return scanSession(tx.QueryRowContext(ctx, `
		SELECT id, session_client_id, title, kind, source_recording_id, source_type, source_app, device_name,
		       started_at, ended_at, duration_ms, primary_asset_id, status,
		       summary, key_conclusions_json, tags_json, stats_json,
		       duplicate_of_session_id, dedup_dismissed,
		       asr_provider, correction_mode, refinement_summary_json, self_participated,
		       created_at, updated_at
		FROM sessions
		WHERE id = ?
	`, sessionID))
}

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var (
		sess             Session
		clientID         sql.NullString
		primaryAssetID   sql.NullString
		dedupDismissed   int
		selfParticipated int
	)
	err := row.Scan(
		&sess.ID, &clientID, &sess.Title, &sess.Kind, &sess.SourceRecordingID,
		&sess.SourceType, &sess.SourceApp, &sess.DeviceName,
		&sess.StartedAt, &sess.EndedAt, &sess.DurationMs, &primaryAssetID, &sess.Status,
		&sess.Summary, &sess.KeyConclusionsJSON, &sess.TagsJSON, &sess.StatsJSON,
		&sess.DuplicateOfSessionID, &dedupDismissed,
		&sess.ASRProvider, &sess.CorrectionMode, &sess.RefinementSummaryJSON, &selfParticipated,
		&sess.CreatedAt, &sess.UpdatedAt,
	)
	if err != nil {
		return Session{}, err
	}
	if clientID.Valid {
		sess.SessionClientID = clientID.String
	}
	if primaryAssetID.Valid {
		sess.PrimaryAssetID = primaryAssetID.String
	}
	sess.DedupDismissed = dedupDismissed != 0
	sess.SelfParticipated = selfParticipated != 0
	return sess, nil
}

// UpdateSessionProcessingMetadata records the effective ASR backend and/or correction mode
// used to produce a session's transcript (empty arguments leave existing column unchanged).
func (s *Store) UpdateSessionProcessingMetadata(ctx context.Context, sessionID, asrProvider, correctionMode string, now time.Time) error {
	sessionID = strings.TrimSpace(sessionID)
	asrProvider = strings.TrimSpace(asrProvider)
	correctionMode = strings.TrimSpace(correctionMode)
	if sessionID == "" || (asrProvider == "" && correctionMode == "") {
		return nil
	}
	nowStr := FormatTimestamp(now.UTC())
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		var clauses []string
		var args []any
		if asrProvider != "" {
			clauses = append(clauses, "asr_provider = ?")
			args = append(args, asrProvider)
		}
		if correctionMode != "" {
			clauses = append(clauses, "correction_mode = ?")
			args = append(args, correctionMode)
		}
		clauses = append(clauses, "updated_at = ?")
		args = append(args, nowStr, sessionID)
		_, err := tx.ExecContext(ctx, "UPDATE sessions SET "+strings.Join(clauses, ", ")+" WHERE id = ?", args...)
		return err
	})
}

func (s *Store) GetRawRecording(ctx context.Context, rawID string) (RawRecording, error) {
	return scanRawRecording(s.reader.QueryRowContext(ctx, `
		SELECT id, sha256, archive_sha256, storage_path, byte_size, original_filename,
		       source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
		       started_at, ended_at, duration_ms, title_hint, tags_json, meta_json,
		       external_source, external_id, timestamp_trusted, status, episode_count, audio_pruned,
		       created_at, updated_at
		FROM raw_recordings
		WHERE id = ?
	`, rawID))
}

func scanRawRecording(row interface{ Scan(...any) error }) (RawRecording, error) {
	var (
		rr          RawRecording
		tsTrusted   int
		audioPruned int
	)
	err := row.Scan(
		&rr.ID, &rr.SHA256, &rr.ArchiveSHA256, &rr.StoragePath, &rr.ByteSize, &rr.OriginalFilename,
		&rr.SourceType, &rr.SourceApp, &rr.DeviceName, &rr.ChannelLayout, &rr.SampleRateHz, &rr.Codec,
		&rr.StartedAt, &rr.EndedAt, &rr.DurationMs, &rr.TitleHint, &rr.TagsJSON, &rr.MetaJSON,
		&rr.ExternalSource, &rr.ExternalID, &tsTrusted, &rr.Status, &rr.EpisodeCount, &audioPruned,
		&rr.CreatedAt, &rr.UpdatedAt,
	)
	if err != nil {
		return RawRecording{}, err
	}
	rr.TimestampTrusted = tsTrusted != 0
	rr.AudioPruned = audioPruned != 0
	return rr, nil
}

func DeriveWindowAssetSHA256(rawSHA256, role string, offsetMs, endMs int64, targetSessionID string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%d|%s", rawSHA256, role, offsetMs, endMs, targetSessionID)))
	return hex.EncodeToString(sum[:])
}

func (s *Store) CompleteSliceJob(ctx context.Context, p SliceCompletion) error {
	enteredAt := time.Now()
	nowUTC := p.Now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, p.JobID, p.LeaseToken, curNow)
		if err != nil {
			return err
		}
		if owned.jobType != "slice" || owned.rawRecordingID != p.RawRecordingID {
			return ErrLeaseLost
		}

		raw, err := scanRawRecording(tx.QueryRowContext(ctx, `
			SELECT id, sha256, archive_sha256, storage_path, byte_size, original_filename,
			       source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
			       started_at, ended_at, duration_ms, title_hint, tags_json, meta_json,
			       external_source, external_id, timestamp_trusted, status, episode_count, audio_pruned,
			       created_at, updated_at
			FROM raw_recordings
			WHERE id = ?
		`, p.RawRecordingID))
		if err != nil {
			return fmt.Errorf("load raw recording %s: %w", p.RawRecordingID, err)
		}

		rawDurationMs := raw.DurationMs
		rawEndedAt := raw.EndedAt
		if rawDurationMs <= 0 && p.RawDurationMs > 0 {
			rawDurationMs = p.RawDurationMs
			if p.RawEndedAt != "" {
				rawEndedAt = p.RawEndedAt
			}
		}

		episodes := p.Episodes

		nowStr := FormatTimestamp(curNow)
		tsTrustedInt := 0
		if raw.TimestampTrusted {
			tsTrustedInt = 1
		}

		for _, ep := range episodes {
			sessionID := uuid.NewV7().String()
			assetID := uuid.NewV7().String()
			jobID := uuid.NewV7().String()
			kind := ep.Kind
			if !IsValidSessionKind(kind) {
				kind = SessionKindConversation
			}
			derivedSHA := DeriveWindowAssetSHA256(raw.SHA256, "primary", ep.SourceOffsetMs, ep.SourceEndMs, "")

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (
					id, title, kind, source_recording_id, source_type, source_app, device_name,
					started_at, ended_at, duration_ms, primary_asset_id, status,
					tags_json, timestamp_trusted, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?)
			`,
				sessionID, ep.Title, kind, raw.ID, raw.SourceType, raw.SourceApp, raw.DeviceName,
				ep.StartedAt, ep.EndedAt, ep.DurationMs, assetID,
				cmp.Or(raw.TagsJSON, "[]"), tsTrustedInt, nowStr, nowStr,
			); err != nil {
				return fmt.Errorf("insert sliced episode session: %w", err)
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (
					id, session_id, chunk_index, is_final_chunk, role,
					source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
					started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path,
					original_filename, meta_json, external_source, external_id,
					source_offset_ms, source_end_ms, active_spans_json, raw_recording_id, created_at
				) VALUES (?, ?, 0, 1, 'primary', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`,
				assetID, sessionID,
				raw.SourceType, raw.SourceApp, raw.DeviceName, raw.ChannelLayout, raw.SampleRateHz, raw.Codec,
				ep.StartedAt, ep.EndedAt, ep.DurationMs, derivedSHA, raw.EffectiveArchiveSHA256(), raw.ByteSize, raw.StoragePath,
				raw.OriginalFilename, raw.MetaJSON, raw.ExternalSource, raw.ExternalID,
				ep.SourceOffsetMs, ep.SourceEndMs, ep.ActiveSpansJSON, raw.ID, nowStr,
			); err != nil {
				return fmt.Errorf("insert sliced episode audio asset: %w", err)
			}

			if _, err := tx.ExecContext(ctx, `
				INSERT INTO jobs (
					id, session_id, asset_id, raw_recording_id, job_type, status, stage,
					attempts, max_attempts, created_at, updated_at
				) VALUES (?, ?, ?, NULL, 'transcribe', 'queued', 'sliced', 0, 3, ?, ?)
			`, jobID, sessionID, assetID, nowStr, nowStr); err != nil {
				return fmt.Errorf("insert sliced episode transcribe job: %w", err)
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE raw_recordings
			SET duration_ms = ?, ended_at = ?, status = 'done', episode_count = ?, updated_at = ?
			WHERE id = ?
		`, rawDurationMs, rawEndedAt, len(episodes), nowStr, raw.ID); err != nil {
			return fmt.Errorf("mark raw recording done: %w", err)
		}

		if _, err := assertJobOwnedTx(ctx, tx, p.JobID, p.LeaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}

		doneStage := "done"
		if len(episodes) == 0 {
			doneStage = "done_empty"
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = ?,
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, doneStage, nowStr, p.JobID, p.LeaseToken)
		if err != nil {
			return fmt.Errorf("complete slice job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) SaveAssetTranscript(ctx context.Context, jobID, leaseToken, sessionID, assetID string, segments []TranscriptSegment, now time.Time) (SessionTranscriptSnapshot, error) {
	return s.SaveAssetTranscriptWithEcho(ctx, jobID, leaseToken, sessionID, assetID, segments, nil, now)
}

func (s *Store) SaveAssetTranscriptWithEcho(ctx context.Context, jobID, leaseToken, sessionID, assetID string, segments []TranscriptSegment, echo *AssetEchoMetrics, now time.Time) (SessionTranscriptSnapshot, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.assetID != assetID {
			return ErrAssetSuperseded
		}
		activeSessionID := owned.sessionID

		if _, err := tx.ExecContext(ctx, `
			DELETE FROM transcript_segments
			WHERE session_id = ?
			  AND (
			      asset_id = ?
			      OR asset_id = ''
			      OR asset_id NOT IN (
			          SELECT id FROM audio_assets WHERE session_id = ? AND role = 'primary'
			      )
			  )
		`, activeSessionID, assetID, activeSessionID); err != nil {
			return fmt.Errorf("delete prior asset transcript segments: %w", err)
		}

		if len(segments) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO transcript_segments (
					session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare transcript segment insert: %w", err)
			}
			defer stmt.Close()

			for _, seg := range segments {
				if _, err := stmt.ExecContext(ctx,
					activeSessionID, assetID, seg.Seq, seg.SpeakerLabel, seg.Channel,
					seg.StartMs, seg.EndMs, seg.Text, seg.Confidence, seg.WordsJSON, seg.CreatedAt,
				); err != nil {
					return fmt.Errorf("insert transcript segment %d: %w", seg.Seq, err)
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE audio_assets SET asr_done = 1, asr_tracks_done = 'left,right', correction_done = 0 WHERE id = ?
		`, assetID); err != nil {
			return fmt.Errorf("mark asset asr_done: %w", err)
		}

		if echo != nil {
			if err := saveAssetEchoMetricsTx(ctx, tx, activeSessionID, assetID, *echo, FormatTimestamp(txNow(nowUTC, enteredAt))); err != nil {
				return err
			}
		}

		if err := reindexTranscriptSegmentsTx(ctx, tx, activeSessionID); err != nil {
			return err
		}

		if _, _, err := ensureAssetRawSnapshotTx(ctx, tx, activeSessionID, assetID); err != nil {
			return err
		}

		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}

		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, activeSessionID, false, "")
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

func (s *Store) ListAssetTranscriptSegments(ctx context.Context, sessionID, assetID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, COALESCE(words_json, ''), source_raw_id, refinement_kind, manual_edited, created_at
		FROM transcript_segments
		WHERE session_id = ? AND asset_id = ?
		ORDER BY start_ms ASC, end_ms ASC, channel ASC, seq ASC, id ASC
	`, sessionID, assetID)
	if err != nil {
		return nil, fmt.Errorf("list asset transcript segments: %w", err)
	}
	defer rows.Close()

	var out []TranscriptSegment
	for rows.Next() {
		var (
			seg             TranscriptSegment
			manualEditedInt int
		)
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel,
			&seg.Channel, &seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.WordsJSON,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan asset transcript segment: %w", err)
		}
		seg.ManualEdited = manualEditedInt != 0
		out = append(out, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate asset transcript segments: %w", err)
	}
	return out, nil
}

func HasASRTrackDone(tracksDone, track string) bool {
	track = strings.TrimSpace(track)
	if track == "" {
		return false
	}
	for part := range strings.SplitSeq(tracksDone, ",") {
		if strings.TrimSpace(part) == track {
			return true
		}
	}
	return false
}

func mergeASRTracksDone(existing, addTrack string) string {
	hasLeft := HasASRTrackDone(existing, "left") || addTrack == "left"
	hasRight := HasASRTrackDone(existing, "right") || addTrack == "right"
	switch {
	case hasLeft && hasRight:
		return "left,right"
	case hasLeft:
		return "left"
	case hasRight:
		return "right"
	default:
		return ""
	}
}

// SaveAssetTrackTranscript persists a single dual-track channel ("left" or "right")
// checkpoint atomically so a later failure/defer on the sibling track does not
// discard or re-transcribe the already-completed track. When markASRDone is true,
// it also marks asr_done=1, reindexes all session segments, and returns the
// finalize snapshot.
func (s *Store) SaveAssetTrackTranscript(
	ctx context.Context,
	jobID, leaseToken, sessionID, assetID, track string,
	segments []TranscriptSegment,
	markASRDone bool,
	now time.Time,
) (SessionTranscriptSnapshot, error) {
	if track != "left" && track != "right" {
		return SessionTranscriptSnapshot{}, &ValidationError{Msg: fmt.Sprintf("invalid dual-track name %q", track)}
	}
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.assetID != assetID {
			return ErrAssetSuperseded
		}
		activeSessionID := owned.sessionID

		var existingTracks string
		if err := tx.QueryRowContext(ctx, `SELECT asr_tracks_done FROM audio_assets WHERE id = ?`, assetID).Scan(&existingTracks); err != nil {
			return fmt.Errorf("load asset asr_tracks_done: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
			DELETE FROM transcript_segments
			WHERE session_id = ?
			  AND asset_id = ?
			  AND channel = ?
		`, activeSessionID, assetID, track); err != nil {
			return fmt.Errorf("delete prior %s track segments: %w", track, err)
		}

		if markASRDone {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM transcript_segments
				WHERE session_id = ?
				  AND (
				      asset_id = ''
				      OR asset_id NOT IN (
				          SELECT id FROM audio_assets WHERE session_id = ? AND role = 'primary'
				      )
				  )
			`, activeSessionID, activeSessionID); err != nil {
				return fmt.Errorf("prune orphaned transcript segments: %w", err)
			}
		}

		if len(segments) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO transcript_segments (
					session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare %s track segment insert: %w", track, err)
			}
			defer stmt.Close()

			for _, seg := range segments {
				if _, err := stmt.ExecContext(ctx,
					activeSessionID, assetID, seg.Seq, seg.SpeakerLabel, track,
					seg.StartMs, seg.EndMs, seg.Text, seg.Confidence, seg.WordsJSON, seg.CreatedAt,
				); err != nil {
					return fmt.Errorf("insert %s track segment %d: %w", track, seg.Seq, err)
				}
			}
		}

		updatedTracks := mergeASRTracksDone(existingTracks, track)
		if markASRDone {
			updatedTracks = "left,right"
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_assets SET asr_done = 1, asr_tracks_done = ?, correction_done = 0 WHERE id = ?
			`, updatedTracks, assetID); err != nil {
				return fmt.Errorf("mark asset asr_done after %s track: %w", track, err)
			}
			if err := reindexTranscriptSegmentsTx(ctx, tx, activeSessionID); err != nil {
				return err
			}
			if _, _, err := ensureAssetRawSnapshotTx(ctx, tx, activeSessionID, assetID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_assets SET asr_tracks_done = ? WHERE id = ?
			`, updatedTracks, assetID); err != nil {
				return fmt.Errorf("update asset asr_tracks_done (%s): %w", updatedTracks, err)
			}
		}

		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}

		if markASRDone {
			loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, activeSessionID, false, "")
			if err != nil {
				return err
			}
			snap = loaded
		}
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

// FinalizeAssetTracksDone marks an asset asr_done=1 when all tracks were already
// checkpointed on a previous attempt before finalization completed.
func (s *Store) FinalizeAssetTracksDone(ctx context.Context, jobID, leaseToken, sessionID, assetID string, now time.Time) (SessionTranscriptSnapshot, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.assetID != assetID {
			return ErrAssetSuperseded
		}
		activeSessionID := owned.sessionID

		if _, err := tx.ExecContext(ctx, `
			UPDATE audio_assets SET asr_done = 1, asr_tracks_done = 'left,right', correction_done = 0 WHERE id = ?
		`, assetID); err != nil {
			return fmt.Errorf("finalize asset asr_done: %w", err)
		}
		if err := reindexTranscriptSegmentsTx(ctx, tx, activeSessionID); err != nil {
			return err
		}
		if _, _, err := ensureAssetRawSnapshotTx(ctx, tx, activeSessionID, assetID); err != nil {
			return err
		}
		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}
		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, activeSessionID, false, "")
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

func (s *Store) UpdateAudioAssetChannelLayout(ctx context.Context, jobID, leaseToken, assetID, channelLayout string, now time.Time) error {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.assetID != assetID {
			return ErrAssetSuperseded
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE audio_assets SET channel_layout = ? WHERE id = ?
		`, strings.TrimSpace(channelLayout), assetID); err != nil {
			return fmt.Errorf("update audio_assets.channel_layout for %s: %w", assetID, err)
		}
		return nil
	})
}

func (s *Store) SaveAssetCorrections(ctx context.Context, jobID, leaseToken, sessionID, assetID string, corrections map[int64]string, now time.Time) (SessionTranscriptSnapshot, error) {
	return s.SaveAssetCorrectionsWithStatus(ctx, jobID, leaseToken, sessionID, assetID, corrections, true, now)
}

func (s *Store) SaveAssetCorrectionsWithStatus(ctx context.Context, jobID, leaseToken, sessionID, assetID string, corrections map[int64]string, markDone bool, now time.Time) (SessionTranscriptSnapshot, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" {
			if err := assertPrimaryAsset(owned); err != nil {
				return err
			}
			if owned.assetID != assetID {
				return ErrAssetSuperseded
			}
		}
		activeSessionID := owned.sessionID

		if len(corrections) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				UPDATE transcript_segments
				SET corrected_text = ?
				WHERE id = ? AND session_id = ? AND asset_id = ?
			`)
			if err != nil {
				return fmt.Errorf("prepare transcript correction update: %w", err)
			}
			defer stmt.Close()

			for _, segID := range slices.Sorted(maps.Keys(corrections)) {
				res, err := stmt.ExecContext(ctx, corrections[segID], segID, activeSessionID, assetID)
				if err != nil {
					return fmt.Errorf("update transcript segment %d corrected_text: %w", segID, err)
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return fmt.Errorf("update transcript segment %d corrected_text: affected %d rows, want 1", segID, n)
				}
			}
		}

		corrDoneInt := 0
		if markDone {
			corrDoneInt = 1
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE audio_assets SET correction_done = ? WHERE id = ?
		`, corrDoneInt, assetID); err != nil {
			return fmt.Errorf("update asset correction_done=%d: %w", corrDoneInt, err)
		}

		if activeSessionID != sessionID {
			if err := reindexTranscriptSegmentsTx(ctx, tx, activeSessionID); err != nil {
				return err
			}
		}

		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}

		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, activeSessionID, true, assetID)
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

func (s *Store) ReplaceAssetCorrections(ctx context.Context, jobID, leaseToken, sessionID, assetID string, corrections map[int64]string, now time.Time) (SessionTranscriptSnapshot, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if owned.sessionID != sessionID {
			return ErrSessionSnapshotStale
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE transcript_segments
			SET corrected_text = ''
			WHERE session_id = ? AND asset_id = ?
		`, sessionID, assetID); err != nil {
			return fmt.Errorf("reset corrected_text for asset %s: %w", assetID, err)
		}
		if len(corrections) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				UPDATE transcript_segments
				SET corrected_text = ?
				WHERE id = ? AND session_id = ? AND asset_id = ?
			`)
			if err != nil {
				return fmt.Errorf("prepare transcript correction replace: %w", err)
			}
			defer stmt.Close()

			for _, segID := range slices.Sorted(maps.Keys(corrections)) {
				res, err := stmt.ExecContext(ctx, corrections[segID], segID, sessionID, assetID)
				if err != nil {
					return fmt.Errorf("replace transcript segment %d corrected_text: %w", segID, err)
				}
				if n, _ := res.RowsAffected(); n != 1 {
					return fmt.Errorf("replace transcript segment %d corrected_text: affected %d rows, want 1", segID, n)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE audio_assets SET correction_done = 1 WHERE id = ?
		`, assetID); err != nil {
			return fmt.Errorf("mark asset correction_done=1 for %s: %w", assetID, err)
		}
		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}
		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, sessionID, true, assetID)
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

func (s *Store) LoadSessionTranscriptForRerun(ctx context.Context, jobID, leaseToken, sessionID, assetID string, now time.Time) (SessionTranscriptSnapshot, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if owned.sessionID != sessionID {
			return ErrSessionSnapshotStale
		}
		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, sessionID, false, assetID)
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

func (s *Store) SessionSpeakerDisplayHash(ctx context.Context, sessionID string) (string, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("begin read tx for speaker snapshot hash: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return computeSessionSpeakerDisplayHashTx(ctx, tx, sessionID)
}

func computeSessionSpeakerDisplayHashTx(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ss.speaker_label,
		       COALESCE(ss.speaker_id, ''),
		       ss.display_name,
		       COALESCE(spk.display_name, ''),
		       ss.resolution_source,
		       ss.confirmed_at
		FROM session_speakers ss
		LEFT JOIN speakers spk ON spk.id = ss.speaker_id
		WHERE ss.session_id = ?
		ORDER BY ss.speaker_label ASC
	`, sessionID)
	if err != nil {
		return "", fmt.Errorf("query session_speakers for snapshot hash (%s): %w", sessionID, err)
	}
	defer rows.Close()

	h := sha256.New()
	for rows.Next() {
		var lbl, spkID, dn, spkDN, src, conf string
		if err := rows.Scan(&lbl, &spkID, &dn, &spkDN, &src, &conf); err != nil {
			return "", fmt.Errorf("scan session_speaker for snapshot hash: %w", err)
		}
		fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00%s\n", lbl, spkID, dn, spkDN, src, conf)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate session_speakers for snapshot hash: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) LoadSessionTranscriptForFinalize(ctx context.Context, jobID, leaseToken, sessionID, assetID string, requireCorrection bool, now time.Time) (SessionTranscriptSnapshot, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt))
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.assetID != assetID {
			return ErrAssetSuperseded
		}
		activeSessionID := owned.sessionID

		res, err := tx.ExecContext(ctx, `
			DELETE FROM transcript_segments
			WHERE session_id = ?
			  AND asset_id != ''
			  AND asset_id NOT IN (
			      SELECT id FROM audio_assets WHERE session_id = ? AND role = 'primary'
			  )
		`, activeSessionID, activeSessionID)
		if err != nil {
			return fmt.Errorf("prune demoted asset segments: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 || activeSessionID != sessionID {
			if err := reindexTranscriptSegmentsTx(ctx, tx, activeSessionID); err != nil {
				return err
			}
		}

		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, activeSessionID, requireCorrection, "")
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

// ReindexTranscriptSegmentsTx renumbers active transcript_segments.seq
// monotonically (0..N-1) in canonical chronological order inside an active tx.
func ReindexTranscriptSegmentsTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	return reindexTranscriptSegmentsTx(ctx, tx, sessionID)
}

func reindexTranscriptSegmentsTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, seq
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY start_ms ASC, end_ms ASC, channel ASC, id ASC
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query segments for reindex: %w", err)
	}
	type segSeq struct {
		id  int64
		seq int
	}
	var items []segSeq
	for rows.Next() {
		var it segSeq
		if err := rows.Scan(&it.id, &it.seq); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan segment for reindex: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate segments for reindex: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close segments for reindex: %w", err)
	}

	for wantSeq, it := range items {
		if it.seq == wantSeq {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE transcript_segments SET seq = ? WHERE id = ?`, wantSeq, it.id); err != nil {
			return fmt.Errorf("update segment %d seq=%d: %w", it.id, wantSeq, err)
		}
	}
	return nil
}

func buildSessionTranscriptSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID string, requireCorrection bool, selfCompletedAssetID string) (SessionTranscriptSnapshot, error) {
	sess, err := getSessionTx(ctx, tx, sessionID)
	if err != nil {
		return SessionTranscriptSnapshot{}, fmt.Errorf("load session %s: %w", sessionID, err)
	}
	allDone, segs, hash, err := computeSessionSnapshotTx(ctx, tx, sessionID, requireCorrection, selfCompletedAssetID)
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return SessionTranscriptSnapshot{
		Session:        sess,
		Segments:       segs,
		AllPrimaryDone: allDone,
		SnapshotHash:   hash,
	}, nil
}

func computeSessionSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID string, requireCorrection bool, selfCompletedAssetID string) (bool, []TranscriptSegment, string, error) {
	h := sha256.New()

	aRows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.asr_done, a.correction_done,
		       EXISTS(
		           SELECT 1 FROM jobs j
		           WHERE j.asset_id = a.id
		             AND j.session_id = a.session_id
		             AND j.job_type = 'transcribe'
		             AND j.status IN ('queued', 'processing')
		       )
		FROM audio_assets a
		WHERE a.session_id = ? AND a.role = 'primary'
		ORDER BY a.chunk_index ASC, a.started_at ASC, a.id ASC
	`, sessionID)
	if err != nil {
		return false, nil, "", fmt.Errorf("query primary assets for snapshot: %w", err)
	}
	primaryCount := 0
	allDone := true
	for aRows.Next() {
		var (
			id             string
			asrDone        int
			correctionDone int
			hasActiveJob   bool
		)
		if err := aRows.Scan(&id, &asrDone, &correctionDone, &hasActiveJob); err != nil {
			_ = aRows.Close()
			return false, nil, "", fmt.Errorf("scan primary asset for snapshot: %w", err)
		}
		primaryCount++
		if asrDone == 0 {
			allDone = false
		}
		if requireCorrection && correctionDone == 0 && hasActiveJob && id != selfCompletedAssetID {
			allDone = false
		}
		fmt.Fprintf(h, "asset|%s|%d|%d\n", id, asrDone, correctionDone)
	}
	if err := aRows.Err(); err != nil {
		_ = aRows.Close()
		return false, nil, "", fmt.Errorf("iterate primary assets for snapshot: %w", err)
	}
	if err := aRows.Close(); err != nil {
		return false, nil, "", fmt.Errorf("close primary assets for snapshot: %w", err)
	}
	if primaryCount == 0 {
		allDone = false
	}

	sRows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, source_raw_id, refinement_kind, manual_edited, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return false, nil, "", fmt.Errorf("query segments for snapshot: %w", err)
	}
	var segs []TranscriptSegment
	for sRows.Next() {
		var (
			seg             TranscriptSegment
			manualEditedInt int
		)
		if err := sRows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		); err != nil {
			_ = sRows.Close()
			return false, nil, "", fmt.Errorf("scan segment for snapshot: %w", err)
		}
		seg.ManualEdited = manualEditedInt != 0
		fmt.Fprintf(h, "seg|%d|%s|%d|%s|%s|%d|%d|%s|%s|%d|%s|%d\n",
			seg.ID, seg.AssetID, seg.Seq, seg.SpeakerLabel, seg.Channel, seg.StartMs, seg.EndMs,
			seg.Text, seg.CorrectedText, seg.SourceRawID, seg.RefinementKind, manualEditedInt)
		segs = append(segs, seg)
	}
	if err := sRows.Err(); err != nil {
		_ = sRows.Close()
		return false, nil, "", fmt.Errorf("iterate segments for snapshot: %w", err)
	}
	if err := sRows.Close(); err != nil {
		return false, nil, "", fmt.Errorf("close segments for snapshot: %w", err)
	}

	return allDone, segs, hex.EncodeToString(h.Sum(nil)), nil
}

func (s *Store) CompleteAssetASROnly(ctx context.Context, jobID, leaseToken, sessionID string, now time.Time) error {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		activeSessionID := owned.sessionID
		nowStr := FormatTimestamp(curNow)
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'done',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("complete asset ASR job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return syncPendingSessionStatusTx(ctx, tx, activeSessionID, jobID, nowStr)
	})
}

func (s *Store) TrySettleStaleFinalizer(ctx context.Context, jobID, leaseToken, sessionID string, requireCorrection bool, now time.Time) (bool, error) {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	var settled bool
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.sessionID != sessionID {
			return nil
		}

		reqCorrInt := 0
		if requireCorrection {
			reqCorrInt = 1
		}
		var hasPendingPrimary bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM audio_assets a
				WHERE a.session_id = ?
				  AND a.role = 'primary'
				  AND (
				      a.asr_done = 0
				      OR (? = 1 AND a.correction_done = 0 AND EXISTS(
				          SELECT 1 FROM jobs j
				          WHERE j.asset_id = a.id
				            AND j.session_id = a.session_id
				            AND j.job_type = 'transcribe'
				            AND j.status IN ('queued', 'processing')
				      ))
				  )
			)
		`, sessionID, reqCorrInt).Scan(&hasPendingPrimary); err != nil {
			return fmt.Errorf("check pending primary assets: %w", err)
		}

		var hasOtherActiveJob bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1
				FROM jobs j
				JOIN audio_assets a ON a.id = j.asset_id
				WHERE j.session_id = ?
				  AND j.id != ?
				  AND j.job_type = 'transcribe'
				  AND a.role = 'primary'
				  AND j.status IN ('queued', 'processing')
			)
		`, sessionID, jobID).Scan(&hasOtherActiveJob); err != nil {
			return fmt.Errorf("check other active primary jobs: %w", err)
		}

		var sessStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM sessions WHERE id = ?`, sessionID).Scan(&sessStatus); err != nil {
			return fmt.Errorf("query session status: %w", err)
		}

		if !hasPendingPrimary && !hasOtherActiveJob && sessStatus != "done" {
			return nil
		}

		nowStr := FormatTimestamp(curNow)
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'done',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("settle stale finalizer job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if hasPendingPrimary {
			if err := syncPendingSessionStatusTx(ctx, tx, sessionID, jobID, nowStr); err != nil {
				return err
			}
		}
		settled = true
		return nil
	})
	return settled, err
}

func (s *Store) CompletePipelineJob(ctx context.Context, p PipelineCompletion) error {
	_, err := s.CompletePipelineJobWithResult(ctx, p)
	return err
}

func (s *Store) CompletePipelineJobWithResult(ctx context.Context, p PipelineCompletion) (PipelineCompletionResult, error) {
	enteredAt := time.Now()
	nowUTC := p.Now.UTC()
	var compRes PipelineCompletionResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, p.JobID, p.LeaseToken, curNow)
		if err != nil {
			return err
		}
		if err := assertPrimaryAsset(owned); err != nil {
			return err
		}
		if owned.sessionID != p.SessionID {
			return ErrSessionSnapshotStale
		}
		nowStr := FormatTimestamp(curNow)

		if p.ExpectedSnapshotHash != "" {
			allDone, _, currentHash, err := computeSessionSnapshotTx(ctx, tx, p.SessionID, p.RequireCorrection, owned.assetID)
			if err != nil {
				return err
			}
			if !allDone || currentHash != p.ExpectedSnapshotHash {
				return ErrSessionSnapshotStale
			}
		}
		if p.ExpectedSpeakerSnapshotHash != "" {
			curSpkHash, err := computeSessionSpeakerDisplayHashTx(ctx, tx, p.SessionID)
			if err != nil {
				return err
			}
			if curSpkHash != p.ExpectedSpeakerSnapshotHash {
				return ErrSpeakerSnapshotStale
			}
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_chunks WHERE session_id = ?`, p.SessionID); err != nil {
			return fmt.Errorf("delete existing semantic chunks: %w", err)
		}
		if len(p.Chunks) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO semantic_chunks (
					id, session_id, chunk_index, start_ms, end_ms,
					speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare semantic chunk insert: %w", err)
			}
			defer stmt.Close()

			for _, ch := range p.Chunks {
				var blob any
				if len(ch.EmbeddingBlob) > 0 {
					blob = ch.EmbeddingBlob
				}
				if _, err := stmt.ExecContext(ctx,
					ch.ID, p.SessionID, ch.ChunkIndex, ch.StartMs, ch.EndMs,
					ch.SpeakerLabelsJSON, ch.Text, ch.EmbeddingModel, ch.EmbeddingDim, blob, ch.CreatedAt,
				); err != nil {
					return fmt.Errorf("insert semantic chunk %d: %w", ch.ChunkIndex, err)
				}
			}
		}

		type preservedSpeaker struct {
			speakerID        sql.NullString
			displayName      string
			resolutionSource string
			confidence       float64
			confirmedAt      string
		}
		existingSpeakers := make(map[string]preservedSpeaker)
		spRows, err := tx.QueryContext(ctx, `
			SELECT speaker_label, speaker_id, display_name, resolution_source, confidence, confirmed_at
			FROM session_speakers
			WHERE session_id = ?
		`, p.SessionID)
		if err != nil {
			return fmt.Errorf("query existing session speakers: %w", err)
		}
		for spRows.Next() {
			var (
				label string
				ps    preservedSpeaker
			)
			if err := spRows.Scan(&label, &ps.speakerID, &ps.displayName, &ps.resolutionSource, &ps.confidence, &ps.confirmedAt); err != nil {
				_ = spRows.Close()
				return fmt.Errorf("scan existing session speaker: %w", err)
			}
			existingSpeakers[label] = ps
		}
		if err := spRows.Err(); err != nil {
			_ = spRows.Close()
			return fmt.Errorf("iterate existing session speakers: %w", err)
		}
		if err := spRows.Close(); err != nil {
			return fmt.Errorf("close existing session speakers: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM session_speakers WHERE session_id = ?`, p.SessionID); err != nil {
			return fmt.Errorf("delete existing session speakers: %w", err)
		}
		activeSpeakerLabels := make(map[string]bool, len(p.Speakers))
		for _, sp := range p.Speakers {
			activeSpeakerLabels[sp.SpeakerLabel] = true
		}
		var confirmedZeroTurnLabels []string
		for _, lbl := range slices.Sorted(maps.Keys(existingSpeakers)) {
			if activeSpeakerLabels[lbl] {
				continue
			}
			if strings.TrimSpace(existingSpeakers[lbl].confirmedAt) != "" {
				confirmedZeroTurnLabels = append(confirmedZeroTurnLabels, lbl)
			}
		}

		if len(p.Speakers) > 0 || len(confirmedZeroTurnLabels) > 0 {
			var selfSpeaker *Speaker
			for _, sp := range p.Speakers {
				if sp.SpeakerLabel == SelfSpeakerLabel {
					sObj, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
					if err != nil {
						return err
					}
					selfSpeaker = &sObj
					break
				}
			}

			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO session_speakers (
					session_id, speaker_label, speaker_id, display_name,
					talk_duration_ms, turn_count, talk_ratio,
					resolution_source, confidence, confirmed_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare session speaker insert: %w", err)
			}
			defer stmt.Close()

			for _, sp := range p.Speakers {
				displayName := sp.DisplayName
				resolutionSource := sp.ResolutionSource
				confidence := sp.Confidence
				confirmedAt := sp.ConfirmedAt
				var speakerID any
				if sp.SpeakerID != "" {
					speakerID = sp.SpeakerID
				}
				if prev, ok := existingSpeakers[sp.SpeakerLabel]; ok {
					skipStaleUnconfirmedVP := p.ResetVoiceprint &&
						prev.resolutionSource == "voiceprint" &&
						strings.TrimSpace(prev.confirmedAt) == ""
					if !skipStaleUnconfirmedVP {
						if prev.displayName != "" {
							displayName = prev.displayName
						}
						if prev.speakerID.Valid && speakerID == nil {
							speakerID = prev.speakerID.String
						}
						if prev.resolutionSource != "" && resolutionSource == "" {
							resolutionSource = prev.resolutionSource
						}
						if prev.confidence > 0 && confidence == 0 {
							confidence = prev.confidence
						}
						if prev.confirmedAt != "" && confirmedAt == "" {
							confirmedAt = prev.confirmedAt
						}
					}
				}
				if sp.SpeakerLabel == SelfSpeakerLabel && selfSpeaker != nil {
					speakerID = selfSpeaker.ID
					displayName = cmp.Or(selfSpeaker.DisplayName, SelfDisplayName)
					resolutionSource = "dual_track"
					confidence = 1.0
					if confirmedAt == "" {
						confirmedAt = nowStr
					}
				}
				if _, err := stmt.ExecContext(ctx,
					p.SessionID, sp.SpeakerLabel, speakerID, displayName,
					sp.TalkDurationMs, sp.TurnCount, sp.TalkRatio,
					resolutionSource, confidence, confirmedAt, nowStr,
				); err != nil {
					return fmt.Errorf("insert session speaker %q: %w", sp.SpeakerLabel, err)
				}
			}

			for _, lbl := range confirmedZeroTurnLabels {
				prev := existingSpeakers[lbl]
				var speakerID any
				if prev.speakerID.Valid {
					speakerID = prev.speakerID.String
				}
				if _, err := stmt.ExecContext(ctx,
					p.SessionID, lbl, speakerID, prev.displayName,
					0, 0, 0.0,
					prev.resolutionSource, prev.confidence, prev.confirmedAt, nowStr,
				); err != nil {
					return fmt.Errorf("preserve confirmed zero-turn session speaker %q: %w", lbl, err)
				}
			}
		}

		if p.ReplacePipelineDrafts {
			if err := replacePipelineDraftsTx(ctx, tx, p.SessionID, p.Drafts); err != nil {
				return err
			}
		}

		var (
			curKind               string
			curStartedAt          string
			curEndedAt            string
			curDurationMs         int64
			curSummary            string
			curKeyConclusionsJSON string
			currentTagsJSON       string
		)
		if err := tx.QueryRowContext(ctx, `
			SELECT kind, started_at, ended_at, duration_ms, summary, key_conclusions_json, tags_json
			FROM sessions
			WHERE id = ?
		`, p.SessionID).Scan(
			&curKind, &curStartedAt, &curEndedAt, &curDurationMs,
			&curSummary, &curKeyConclusionsJSON, &currentTagsJSON,
		); err != nil {
			return fmt.Errorf("query current session state: %w", err)
		}
		mergedTagsJSON := mergeTagArraysJSON(currentTagsJSON, p.NewTags)

		kind := curKind
		if p.UpdateKind && IsValidSessionKind(p.Kind) {
			kind = p.Kind
		}

		summary := curSummary
		keyConclusionsJSON := cmp.Or(curKeyConclusionsJSON, "[]")
		if p.UpdateSummary {
			summary = p.Summary
			keyConclusionsJSON = cmp.Or(p.KeyConclusionsJSON, "[]")
		}

		durationMs := curDurationMs
		endedAt := curEndedAt
		if durationMs <= 0 && p.DurationMs > 0 {
			durationMs = p.DurationMs
			if st, ok := parseTimestamp(curStartedAt); ok {
				if et, etOK := parseTimestamp(curEndedAt); !etOK || !et.After(st) {
					endedAt = FormatTimestamp(st.Add(time.Duration(durationMs) * time.Millisecond))
				}
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET kind = ?,
			    ended_at = ?,
			    duration_ms = ?,
			    summary = ?,
			    key_conclusions_json = ?,
			    tags_json = ?,
			    stats_json = ?,
			    status = 'done',
			    updated_at = ?
			WHERE id = ?
		`,
			kind, endedAt, durationMs, summary, keyConclusionsJSON, mergedTagsJSON, p.StatsJSON,
			nowStr, p.SessionID,
		); err != nil {
			return fmt.Errorf("update completed session: %w", err)
		}

		if _, err := assertJobOwnedTx(ctx, tx, p.JobID, p.LeaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'done',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, p.JobID, p.LeaseToken)
		if err != nil {
			return fmt.Errorf("complete job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if p.ResetVoiceprint {
			vpRes, err := ResetSessionVoiceprintAfterStructuralChangeTx(ctx, tx, p.SessionID, nowStr, ResetSessionVoiceprintOptions{
				EnqueueNew: p.EnqueueVoiceprint,
			})
			if err != nil {
				return err
			}
			compRes.VoiceprintReset = vpRes
		} else {
			if p.SupersedeStaleVoiceprint {
				leases, superseded, err := SupersedeActiveVoiceprintJobsTx(ctx, tx, p.SessionID, nowStr)
				if err != nil {
					return err
				}
				compRes.VoiceprintReset.CancelledLeases = leases
				compRes.VoiceprintReset.SupersededJobs = superseded
				needsSuccessor := superseded > 0
				if !needsSuccessor && p.EnqueueVoiceprint {
					// Also re-enqueue when an in-flight voiceprint job raced ahead of
					// finalization and already settled itself as stale_transcript after
					// our refined-segment replacement changed segment IDs.
					var latestDoneStage string
					stageErr := tx.QueryRowContext(ctx, `
						SELECT stage
						FROM jobs
						WHERE session_id = ?
						  AND job_type = 'voiceprint'
						  AND status = 'done'
						ORDER BY updated_at DESC, id DESC
						LIMIT 1
					`, p.SessionID).Scan(&latestDoneStage)
					if stageErr == nil && latestDoneStage == "stale_transcript" {
						needsSuccessor = true
					} else if stageErr != nil && !errors.Is(stageErr, sql.ErrNoRows) {
						return fmt.Errorf("check latest done voiceprint job for %s: %w", p.SessionID, stageErr)
					}
				}
				if needsSuccessor && p.EnqueueVoiceprint {
					jobID, enqueued, err := enqueueEligibleVoiceprintForSessionTx(ctx, tx, p.SessionID, nowStr)
					if err != nil {
						return err
					}
					compRes.VoiceprintReset.EnqueuedJobID = jobID
					compRes.VoiceprintReset.Enqueued = enqueued
				}
			}
			if _, err := DetachZeroTurnVerifiedEmbeddingsTx(ctx, tx, p.SessionID); err != nil {
				return err
			}
			if err := ClearVoiceprintAttemptsTx(ctx, tx, p.SessionID); err != nil {
				return err
			}
		}
		if _, err := RecomputeSessionSelfParticipatedTx(ctx, tx, p.SessionID, "", nowStr); err != nil {
			return err
		}
		if err := ReconcileSessionDuplicatesTx(ctx, tx, p.SessionID, nowStr); err != nil {
			return err
		}
		return nil
	})
	return compRes, err
}

func (s *Store) CompleteStageRerunEmbedJob(ctx context.Context, jobID, leaseToken, sessionID, expectedSpeakerHash string, chunks []SemanticChunk, now time.Time) error {
	enteredAt := time.Now()
	nowUTC := now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if owned.jobType != "rerun_embed" || owned.sessionID != sessionID {
			return ErrLeaseLost
		}
		if expectedSpeakerHash != "" {
			curSpkHash, err := computeSessionSpeakerDisplayHashTx(ctx, tx, sessionID)
			if err != nil {
				return err
			}
			if curSpkHash != expectedSpeakerHash {
				return ErrSpeakerSnapshotStale
			}
		}
		nowStr := FormatTimestamp(curNow)

		if _, err := tx.ExecContext(ctx, `DELETE FROM semantic_chunks WHERE session_id = ?`, sessionID); err != nil {
			return fmt.Errorf("delete existing semantic chunks for rerun_embed: %w", err)
		}
		if len(chunks) > 0 {
			stmt, err := tx.PrepareContext(ctx, `
				INSERT INTO semantic_chunks (
					id, session_id, chunk_index, start_ms, end_ms,
					speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`)
			if err != nil {
				return fmt.Errorf("prepare semantic chunk insert for rerun_embed: %w", err)
			}
			defer stmt.Close()

			for _, ch := range chunks {
				var blob any
				if len(ch.EmbeddingBlob) > 0 {
					blob = ch.EmbeddingBlob
				}
				if _, err := stmt.ExecContext(ctx,
					ch.ID, sessionID, ch.ChunkIndex, ch.StartMs, ch.EndMs,
					ch.SpeakerLabelsJSON, ch.Text, ch.EmbeddingModel, ch.EmbeddingDim, blob, ch.CreatedAt,
				); err != nil {
					return fmt.Errorf("insert semantic chunk %d for rerun_embed: %w", ch.ChunkIndex, err)
				}
			}
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'done',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, jobID, leaseToken)
		if err != nil {
			return fmt.Errorf("complete rerun_embed job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		return nil
	})
}

func (s *Store) CompleteStageRerunSummarizeJob(ctx context.Context, p PipelineCompletion) error {
	enteredAt := time.Now()
	nowUTC := p.Now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, p.JobID, p.LeaseToken, curNow)
		if err != nil {
			return err
		}
		if owned.jobType != "rerun_summarize" || owned.sessionID != p.SessionID {
			return ErrLeaseLost
		}
		nowStr := FormatTimestamp(curNow)

		var (
			curKind               string
			curSummary            string
			curKeyConclusionsJSON string
			currentTagsJSON       string
		)
		if err := tx.QueryRowContext(ctx, `
			SELECT kind, summary, key_conclusions_json, tags_json
			FROM sessions
			WHERE id = ?
		`, p.SessionID).Scan(&curKind, &curSummary, &curKeyConclusionsJSON, &currentTagsJSON); err != nil {
			return fmt.Errorf("query session for rerun_summarize: %w", err)
		}

		mergedTagsJSON := mergeTagArraysJSON(currentTagsJSON, p.NewTags)
		kind := curKind
		if p.UpdateKind && IsValidSessionKind(p.Kind) {
			kind = p.Kind
		}
		summary := curSummary
		keyConclusionsJSON := cmp.Or(curKeyConclusionsJSON, "[]")
		if p.UpdateSummary {
			summary = p.Summary
			keyConclusionsJSON = cmp.Or(p.KeyConclusionsJSON, "[]")
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET kind = ?,
			    summary = ?,
			    key_conclusions_json = ?,
			    tags_json = ?,
			    updated_at = ?
			WHERE id = ?
		`, kind, summary, keyConclusionsJSON, mergedTagsJSON, nowStr, p.SessionID); err != nil {
			return fmt.Errorf("update session summary for rerun_summarize: %w", err)
		}

		if p.ReplacePipelineDrafts {
			if err := replacePipelineDraftsTx(ctx, tx, p.SessionID, p.Drafts); err != nil {
				return err
			}
			if _, err := RecomputeSessionSelfParticipatedTx(ctx, tx, p.SessionID, "", nowStr); err != nil {
				return err
			}
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE jobs
			SET status = 'done',
			    stage = 'done',
			    lease_until = NULL,
			    lease_token = '',
			    last_error = '',
			    updated_at = ?
			WHERE id = ? AND status = 'processing' AND lease_token = ?
		`, nowStr, p.JobID, p.LeaseToken)
		if err != nil {
			return fmt.Errorf("complete rerun_summarize job: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrLeaseLost
		}
		if err := ReconcileSessionDuplicatesTx(ctx, tx, p.SessionID, nowStr); err != nil {
			return err
		}
		return nil
	})
}

func replacePipelineDraftsTx(ctx context.Context, tx *sql.Tx, sessionID string, drafts []EditDraft) error {
	type draftKey struct {
		editType string
		payload  string
	}
	type renameKey struct {
		label string
		name  string
	}
	reviewedDrafts := make(map[draftKey]bool)
	reviewedRenames := make(map[renameKey]bool)
	reviewedTitles := make(map[string]bool)

	drRows, err := tx.QueryContext(ctx, `
		SELECT edit_type, payload_json
		FROM edit_drafts
		WHERE session_id = ? AND status IN ('approved', 'rejected')
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query reviewed drafts: %w", err)
	}
	for drRows.Next() {
		var k draftKey
		if err := drRows.Scan(&k.editType, &k.payload); err != nil {
			_ = drRows.Close()
			return fmt.Errorf("scan reviewed draft: %w", err)
		}
		reviewedDrafts[k] = true
		switch k.editType {
		case "rename_speaker":
			var p struct {
				SpeakerLabel string `json:"speaker_label"`
				DisplayName  string `json:"display_name"`
			}
			if err := json.Unmarshal([]byte(k.payload), &p); err == nil {
				lbl := strings.TrimSpace(p.SpeakerLabel)
				dn := strings.TrimSpace(p.DisplayName)
				if lbl != "" && dn != "" {
					reviewedRenames[renameKey{label: lbl, name: dn}] = true
				}
			}
		case "update_title":
			var p struct {
				Title string `json:"title"`
			}
			if err := json.Unmarshal([]byte(k.payload), &p); err == nil {
				if title := strings.TrimSpace(p.Title); title != "" {
					reviewedTitles[title] = true
				}
			}
		}
	}
	if err := drRows.Err(); err != nil {
		_ = drRows.Close()
		return fmt.Errorf("iterate reviewed drafts: %w", err)
	}
	if err := drRows.Close(); err != nil {
		return fmt.Errorf("close reviewed drafts: %w", err)
	}

	type speakerGuard struct {
		displayName      string
		resolutionSource string
	}
	existingSpeakers := make(map[string]speakerGuard)
	spRows, err := tx.QueryContext(ctx, `
		SELECT speaker_label, display_name, resolution_source
		FROM session_speakers
		WHERE session_id = ?
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query session speakers for pipeline drafts: %w", err)
	}
	for spRows.Next() {
		var (
			lbl string
			sg  speakerGuard
		)
		if err := spRows.Scan(&lbl, &sg.displayName, &sg.resolutionSource); err != nil {
			_ = spRows.Close()
			return fmt.Errorf("scan session speaker for pipeline drafts: %w", err)
		}
		existingSpeakers[lbl] = sg
	}
	if err := spRows.Err(); err != nil {
		_ = spRows.Close()
		return fmt.Errorf("iterate session speakers for pipeline drafts: %w", err)
	}
	if err := spRows.Close(); err != nil {
		return fmt.Errorf("close session speakers for pipeline drafts: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM edit_drafts
		WHERE session_id = ?
		  AND status = 'pending_review'
		  AND source = 'pipeline'
		  AND edit_type IN ('rename_speaker', 'update_title')
	`, sessionID); err != nil {
		return fmt.Errorf("delete prior pending pipeline drafts: %w", err)
	}

	if len(drafts) == 0 {
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO edit_drafts (
			id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return fmt.Errorf("prepare edit draft insert: %w", err)
	}
	defer stmt.Close()

	for _, d := range drafts {
		if reviewedDrafts[draftKey{editType: d.EditType, payload: d.PayloadJSON}] {
			continue
		}
		switch d.EditType {
		case "rename_speaker":
			var payload struct {
				SpeakerLabel string `json:"speaker_label"`
				DisplayName  string `json:"display_name"`
			}
			if err := json.Unmarshal([]byte(d.PayloadJSON), &payload); err == nil {
				lbl := strings.TrimSpace(payload.SpeakerLabel)
				dn := strings.TrimSpace(payload.DisplayName)
				if prev, ok := existingSpeakers[lbl]; ok && (strings.TrimSpace(prev.displayName) != "" || prev.resolutionSource == "dismissed") {
					continue
				}
				if lbl != "" && dn != "" && reviewedRenames[renameKey{label: lbl, name: dn}] {
					continue
				}
			}
		case "update_title":
			var payload struct {
				Title string `json:"title"`
			}
			if err := json.Unmarshal([]byte(d.PayloadJSON), &payload); err == nil {
				if title := strings.TrimSpace(payload.Title); title != "" && reviewedTitles[title] {
					continue
				}
			}
		}
		status := cmp.Or(d.Status, "pending_review")
		source := cmp.Or(d.Source, "pipeline")
		if _, err := stmt.ExecContext(ctx,
			d.ID, sessionID, d.EditType, d.PayloadJSON, d.DiffPreview, d.Reason, status, source, d.BaseSnapshot, d.CreatedAt,
		); err != nil {
			return fmt.Errorf("insert edit draft %s: %w", d.ID, err)
		}
	}
	return nil
}

func mergeTagArraysJSON(existingJSON string, incoming []string) string {
	var rawExisting []string
	if strings.TrimSpace(existingJSON) != "" {
		_ = json.Unmarshal([]byte(existingJSON), &rawExisting)
	}
	merged := make([]string, 0, len(rawExisting)+len(incoming))
	for _, tag := range rawExisting {
		trimmed := strings.TrimSpace(tag)
		if trimmed != "" && !slices.Contains(merged, trimmed) {
			merged = append(merged, trimmed)
		}
	}
	for _, tag := range incoming {
		trimmed := strings.TrimSpace(tag)
		if trimmed != "" && !slices.Contains(merged, trimmed) {
			merged = append(merged, trimmed)
		}
	}
	if len(merged) == 0 {
		return "[]"
	}
	b, err := json.Marshal(merged)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// ListTranscriptSegments returns a session's transcript segments ordered by seq.
// By contract, words_json is omitted by default to keep list/display queries fast;
// callers needing word-level timestamps should use ListTranscriptSegmentsWithWords.
func (s *Store) ListTranscriptSegments(ctx context.Context, sessionID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, source_raw_id, refinement_kind, manual_edited, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TranscriptSegment
	for rows.Next() {
		var (
			seg             TranscriptSegment
			manualEditedInt int
		)
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		); err != nil {
			return nil, err
		}
		seg.ManualEdited = manualEditedInt != 0
		out = append(out, seg)
	}
	return out, rows.Err()
}

// ListTranscriptSegmentsWithWords returns a session's transcript segments including
// optional word-level timestamps (words_json) bound to raw text.
func (s *Store) ListTranscriptSegmentsWithWords(ctx context.Context, sessionID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, COALESCE(words_json, ''), source_raw_id, refinement_kind, manual_edited, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []TranscriptSegment
	for rows.Next() {
		var (
			seg             TranscriptSegment
			manualEditedInt int
		)
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.WordsJSON,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		); err != nil {
			return nil, err
		}
		seg.ManualEdited = manualEditedInt != 0
		out = append(out, seg)
	}
	return out, rows.Err()
}

func (s *Store) ListSemanticChunks(ctx context.Context, sessionID string) ([]SemanticChunk, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, chunk_index, start_ms, end_ms,
		       speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at
		FROM semantic_chunks
		WHERE session_id = ?
		ORDER BY chunk_index ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SemanticChunk
	for rows.Next() {
		var ch SemanticChunk
		if err := rows.Scan(
			&ch.ID, &ch.SessionID, &ch.ChunkIndex, &ch.StartMs, &ch.EndMs,
			&ch.SpeakerLabelsJSON, &ch.Text, &ch.EmbeddingModel, &ch.EmbeddingDim, &ch.EmbeddingBlob, &ch.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, ch)
	}
	return out, rows.Err()
}

func (s *Store) ListSessionSpeakers(ctx context.Context, sessionID string) ([]SessionSpeaker, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT ss.session_id, ss.speaker_label, ss.speaker_id, ss.display_name,
		       COALESCE(spk.is_self, 0),
		       ss.talk_duration_ms, ss.turn_count, ss.talk_ratio,
		       ss.resolution_source, ss.confidence, ss.confirmed_at, ss.updated_at
		FROM session_speakers ss
		LEFT JOIN speakers spk ON spk.id = ss.speaker_id
		WHERE ss.session_id = ?
		ORDER BY CASE WHEN ss.speaker_label = ? OR COALESCE(spk.is_self, 0) = 1 THEN 0 ELSE 1 END,
		         ss.talk_duration_ms DESC, ss.speaker_label ASC
	`, sessionID, SelfSpeakerLabel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SessionSpeaker
	for rows.Next() {
		var (
			sp        SessionSpeaker
			speakerID sql.NullString
			isSelfInt int
		)
		if err := rows.Scan(
			&sp.SessionID, &sp.SpeakerLabel, &speakerID, &sp.DisplayName,
			&isSelfInt,
			&sp.TalkDurationMs, &sp.TurnCount, &sp.TalkRatio,
			&sp.ResolutionSource, &sp.Confidence, &sp.ConfirmedAt, &sp.UpdatedAt,
		); err != nil {
			return nil, err
		}
		if speakerID.Valid {
			sp.SpeakerID = speakerID.String
		}
		sp.IsSelf = sp.SpeakerLabel == SelfSpeakerLabel || isSelfInt != 0
		out = append(out, sp)
	}
	return out, rows.Err()
}

func (s *Store) ListEditDrafts(ctx context.Context, sessionID string) ([]EditDraft, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at, reviewed_at
		FROM edit_drafts
		WHERE session_id = ?
		ORDER BY created_at ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []EditDraft
	for rows.Next() {
		var (
			d          EditDraft
			reviewedAt sql.NullString
		)
		if err := rows.Scan(
			&d.ID, &d.SessionID, &d.EditType, &d.PayloadJSON, &d.DiffPreview,
			&d.Reason, &d.Status, &d.Source, &d.BaseSnapshot, &d.CreatedAt, &reviewedAt,
		); err != nil {
			return nil, err
		}
		if reviewedAt.Valid {
			d.ReviewedAt = reviewedAt.String
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// EnsureAssetRawSnapshotTx lazily freezes the pure ASR baseline of a single
// (session_id, asset_id) into raw_transcript_segments when no snapshot exists
// yet, copying only original fields (never corrected_text) and backfilling
// transcript_segments.source_raw_id for that asset's rows.
func EnsureAssetRawSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID, assetID string) error {
	_, _, err := ensureAssetRawSnapshotTx(ctx, tx, sessionID, assetID)
	return err
}

// EnsureSessionRawSnapshotTx ensures every asset present in a session's active
// transcript_segments has an immutable raw_transcript_segments snapshot without
// mutating any asset that already has one.
func EnsureSessionRawSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return &ValidationError{Msg: "session_id is required"}
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT asset_id
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY asset_id ASC
	`, sessionID)
	if err != nil {
		return fmt.Errorf("list distinct asset_ids for raw snapshot (%s): %w", sessionID, err)
	}
	var assetIDs []string
	for rows.Next() {
		var aid string
		if err := rows.Scan(&aid); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan asset_id for raw snapshot (%s): %w", sessionID, err)
		}
		assetIDs = append(assetIDs, aid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate asset_ids for raw snapshot (%s): %w", sessionID, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close asset_ids for raw snapshot (%s): %w", sessionID, err)
	}
	for _, aid := range assetIDs {
		if _, _, err := ensureAssetRawSnapshotTx(ctx, tx, sessionID, aid); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) EnsureAssetRawSnapshot(ctx context.Context, sessionID, assetID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return &ValidationError{Msg: "session_id is required"}
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return EnsureAssetRawSnapshotTx(ctx, tx, sessionID, assetID)
	})
}

func (s *Store) EnsureSessionRawSnapshot(ctx context.Context, sessionID string) error {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return &ValidationError{Msg: "session_id is required"}
	}
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
		return EnsureSessionRawSnapshotTx(ctx, tx, sessionID)
	})
}

func ensureAssetRawSnapshotTx(ctx context.Context, tx *sql.Tx, sessionID, assetID string) (map[int64]int64, map[int]int64, error) {
	sessionID = strings.TrimSpace(sessionID)
	assetID = strings.TrimSpace(assetID)
	if sessionID == "" {
		return nil, nil, &ValidationError{Msg: "session_id is required"}
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM raw_transcript_segments
			WHERE session_id = ? AND asset_id = ?
		)
	`, sessionID, assetID).Scan(&exists); err != nil {
		return nil, nil, fmt.Errorf("check raw_transcript_segments existence (%s/%s): %w", sessionID, assetID, err)
	}
	if exists {
		return nil, nil, nil
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, COALESCE(words_json, ''), created_at
		FROM transcript_segments
		WHERE session_id = ? AND asset_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID, assetID)
	if err != nil {
		return nil, nil, fmt.Errorf("load active segments for raw snapshot (%s/%s): %w", sessionID, assetID, err)
	}
	type activeRow struct {
		id           int64
		seq          int
		speakerLabel string
		channel      string
		startMs      int64
		endMs        int64
		text         string
		confidence   float64
		wordsJSON    string
		createdAt    string
	}
	var active []activeRow
	for rows.Next() {
		var r activeRow
		if err := rows.Scan(
			&r.id, &r.seq, &r.speakerLabel, &r.channel,
			&r.startMs, &r.endMs, &r.text, &r.confidence, &r.wordsJSON, &r.createdAt,
		); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("scan active segment for raw snapshot (%s/%s): %w", sessionID, assetID, err)
		}
		active = append(active, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("iterate active segments for raw snapshot (%s/%s): %w", sessionID, assetID, err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close active segments for raw snapshot (%s/%s): %w", sessionID, assetID, err)
	}
	if len(active) == 0 {
		return nil, nil, nil
	}

	insStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO raw_transcript_segments (
			session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, words_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare raw_transcript_segments insert: %w", err)
	}
	defer insStmt.Close()

	updStmt, err := tx.PrepareContext(ctx, `
		UPDATE transcript_segments
		SET source_raw_id = ?
		WHERE id = ?
	`)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare source_raw_id backfill: %w", err)
	}
	defer updStmt.Close()

	bySegID := make(map[int64]int64, len(active))
	bySeq := make(map[int]int64, len(active))
	for _, r := range active {
		res, err := insStmt.ExecContext(ctx,
			sessionID, assetID, r.seq, r.speakerLabel, r.channel,
			r.startMs, r.endMs, r.text, r.confidence, r.wordsJSON, r.createdAt,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("insert raw_transcript_segments (session=%s asset=%s seq=%d): %w", sessionID, assetID, r.seq, err)
		}
		rawID, err := res.LastInsertId()
		if err != nil {
			return nil, nil, fmt.Errorf("read raw_transcript_segments insert id: %w", err)
		}
		if _, err := updStmt.ExecContext(ctx, rawID, r.id); err != nil {
			return nil, nil, fmt.Errorf("backfill source_raw_id=%d on segment %d: %w", rawID, r.id, err)
		}
		bySegID[r.id] = rawID
		bySeq[r.seq] = rawID
	}
	return bySegID, bySeq, nil
}

// ListRawAssetTranscriptSegments returns immutable raw ASR segments for a
// specific (session_id, asset_id), including words_json, ordered by seq.
func (s *Store) ListRawAssetTranscriptSegments(ctx context.Context, sessionID, assetID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, COALESCE(words_json, ''), created_at
		FROM raw_transcript_segments
		WHERE session_id = ? AND asset_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID, assetID)
	if err != nil {
		return nil, fmt.Errorf("list raw asset transcript segments: %w", err)
	}
	defer rows.Close()

	var out []TranscriptSegment
	for rows.Next() {
		var seg TranscriptSegment
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.Confidence, &seg.WordsJSON, &seg.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan raw asset transcript segment: %w", err)
		}
		seg.SourceRawID = seg.ID
		out = append(out, seg)
	}
	return out, rows.Err()
}

// ListRawSessionTranscriptSegments returns all immutable raw ASR segments for a
// session in chronological order (matching reindexTranscriptSegmentsTx),
// including words_json.
func (s *Store) ListRawSessionTranscriptSegments(ctx context.Context, sessionID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, COALESCE(words_json, ''), created_at
		FROM raw_transcript_segments
		WHERE session_id = ?
		ORDER BY start_ms ASC, end_ms ASC, channel ASC, seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list raw session transcript segments: %w", err)
	}
	defer rows.Close()

	var out []TranscriptSegment
	for rows.Next() {
		var seg TranscriptSegment
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.Confidence, &seg.WordsJSON, &seg.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan raw session transcript segment: %w", err)
		}
		seg.SourceRawID = seg.ID
		out = append(out, seg)
	}
	return out, rows.Err()
}

// HasRawTranscriptSegments reports whether immutable raw_transcript_segments
// rows exist for the given session.
func (s *Store) HasRawTranscriptSegments(ctx context.Context, sessionID string) (bool, error) {
	var exists bool
	if err := s.reader.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM raw_transcript_segments WHERE session_id = ?)
	`, strings.TrimSpace(sessionID)).Scan(&exists); err != nil {
		return false, fmt.Errorf("check raw_transcript_segments existence (%s): %w", sessionID, err)
	}
	return exists, nil
}

// ComputeSessionStructureSignatureTx hashes active segment structural fields
// (asset_id, seq, speaker_label, channel, start_ms, end_ms, words_json) without
// autoincrement row IDs, so callers can detect whether a restore or edit changed
// speaker attribution, segment boundaries, or word alignments.
func ComputeSessionStructureSignatureTx(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT asset_id, seq, speaker_label, channel, start_ms, end_ms, COALESCE(words_json, '')
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return "", fmt.Errorf("query transcript segments for structure signature (%s): %w", sessionID, err)
	}
	defer rows.Close()

	h := sha256.New()
	for rows.Next() {
		var (
			assetID, speakerLabel, channel, wordsJSON string
			seq                                       int
			startMs, endMs                            int64
		)
		if err := rows.Scan(&assetID, &seq, &speakerLabel, &channel, &startMs, &endMs, &wordsJSON); err != nil {
			return "", fmt.Errorf("scan transcript segment for structure signature: %w", err)
		}
		fmt.Fprintf(h, "%s\x00%d\x00%s\x00%s\x00%d\x00%d\x00%s\n",
			assetID, seq, speakerLabel, channel, startMs, endMs, wordsJSON)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate transcript segments for structure signature: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeTranscriptVersionFromSegments produces a compact deterministic version
// token over active (id, seq) pairs so Web manual edits and splits can detect
// stale seq addresses after a concurrent split or restore.
func ComputeTranscriptVersionFromSegments(segs []TranscriptSegment) string {
	h := sha256.New()
	for _, seg := range segs {
		fmt.Fprintf(h, "%d:%d\n", seg.ID, seg.Seq)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// ComputeTranscriptVersionTx computes the active (id, seq) version token inside
// an existing SQLite transaction.
func ComputeTranscriptVersionTx(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, seq
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return "", fmt.Errorf("query transcript segments for version (%s): %w", sessionID, err)
	}
	defer rows.Close()

	h := sha256.New()
	for rows.Next() {
		var (
			id  int64
			seq int
		)
		if err := rows.Scan(&id, &seq); err != nil {
			return "", fmt.Errorf("scan transcript segment for version: %w", err)
		}
		fmt.Fprintf(h, "%d:%d\n", id, seq)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("iterate transcript segments for version: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// GetRawSegmentsByIDs fetches raw_transcript_segments by IDs (optionally scoped
// to sessionID when non-empty) and returns them keyed by raw segment ID.
func (s *Store) GetRawSegmentsByIDs(ctx context.Context, sessionID string, ids []int64) (map[int64]TranscriptSegment, error) {
	out := make(map[int64]TranscriptSegment)
	sessionID = strings.TrimSpace(sessionID)

	uniqueIDs := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return out, nil
	}
	slices.Sort(uniqueIDs)

	const chunkSize = 500
	for start := 0; start < len(uniqueIDs); start += chunkSize {
		end := min(len(uniqueIDs), start+chunkSize)
		batch := uniqueIDs[start:end]

		placeholders := strings.Repeat("?,", len(batch))
		placeholders = placeholders[:len(placeholders)-1]

		var (
			query string
			args  []any
		)
		if sessionID != "" {
			query = `
				SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, COALESCE(words_json, ''), created_at
				FROM raw_transcript_segments
				WHERE session_id = ? AND id IN (` + placeholders + `)
			`
			args = make([]any, 0, len(batch)+1)
			args = append(args, sessionID)
		} else {
			query = `
				SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, COALESCE(words_json, ''), created_at
				FROM raw_transcript_segments
				WHERE id IN (` + placeholders + `)
			`
			args = make([]any, 0, len(batch))
		}
		for _, id := range batch {
			args = append(args, id)
		}

		rows, err := s.reader.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("get raw segments by ids: %w", err)
		}
		for rows.Next() {
			var seg TranscriptSegment
			if err := rows.Scan(
				&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
				&seg.StartMs, &seg.EndMs, &seg.Text, &seg.Confidence, &seg.WordsJSON, &seg.CreatedAt,
			); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan raw segment by id: %w", err)
			}
			seg.SourceRawID = seg.ID
			out[seg.ID] = seg
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate raw segments by ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close raw segments by ids: %w", err)
		}
	}
	return out, nil
}

// RecomputeSessionRefinementSummaryTx deterministically computes and persists
// sessions.refinement_summary_json by diffing raw_transcript_segments against
// active transcript_segments within the same transaction.
func RecomputeSessionRefinementSummaryTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) (RefinementSummary, string, error) {
	rawRows, err := tx.QueryContext(ctx, `
		SELECT id, speaker_label, text
		FROM raw_transcript_segments
		WHERE session_id = ?
		ORDER BY id ASC
	`, sessionID)
	if err != nil {
		return RefinementSummary{}, "", fmt.Errorf("query raw segments for refinement summary (%s): %w", sessionID, err)
	}
	type rawEntry struct {
		id           int64
		speakerLabel string
		text         string
	}
	var raws []rawEntry
	for rawRows.Next() {
		var r rawEntry
		if err := rawRows.Scan(&r.id, &r.speakerLabel, &r.text); err != nil {
			_ = rawRows.Close()
			return RefinementSummary{}, "", fmt.Errorf("scan raw segment for refinement summary: %w", err)
		}
		raws = append(raws, r)
	}
	if err := rawRows.Err(); err != nil {
		_ = rawRows.Close()
		return RefinementSummary{}, "", fmt.Errorf("iterate raw segments for refinement summary: %w", err)
	}
	if err := rawRows.Close(); err != nil {
		return RefinementSummary{}, "", fmt.Errorf("close raw segments for refinement summary: %w", err)
	}

	if len(raws) == 0 {
		if nowStr != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET refinement_summary_json = '', updated_at = ? WHERE id = ?
			`, nowStr, sessionID); err != nil {
				return RefinementSummary{}, "", fmt.Errorf("clear refinement_summary_json for %s: %w", sessionID, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions SET refinement_summary_json = '' WHERE id = ?
			`, sessionID); err != nil {
				return RefinementSummary{}, "", fmt.Errorf("clear refinement_summary_json for %s: %w", sessionID, err)
			}
		}
		return RefinementSummary{}, "", nil
	}

	actRows, err := tx.QueryContext(ctx, `
		SELECT source_raw_id, speaker_label, text, corrected_text, refinement_kind
		FROM transcript_segments
		WHERE session_id = ? AND source_raw_id > 0
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return RefinementSummary{}, "", fmt.Errorf("query active segments for refinement summary (%s): %w", sessionID, err)
	}
	type actEntry struct {
		sourceRawID    int64
		speakerLabel   string
		text           string
		correctedText  string
		refinementKind string
	}
	byRawID := make(map[int64][]actEntry, len(raws))
	for actRows.Next() {
		var a actEntry
		if err := actRows.Scan(&a.sourceRawID, &a.speakerLabel, &a.text, &a.correctedText, &a.refinementKind); err != nil {
			_ = actRows.Close()
			return RefinementSummary{}, "", fmt.Errorf("scan active segment for refinement summary: %w", err)
		}
		byRawID[a.sourceRawID] = append(byRawID[a.sourceRawID], a)
	}
	if err := actRows.Err(); err != nil {
		_ = actRows.Close()
		return RefinementSummary{}, "", fmt.Errorf("iterate active segments for refinement summary: %w", err)
	}
	if err := actRows.Close(); err != nil {
		return RefinementSummary{}, "", fmt.Errorf("close active segments for refinement summary: %w", err)
	}

	var summary RefinementSummary
	for _, r := range raws {
		children := byRawID[r.id]
		if len(children) == 0 {
			summary.Dropped++
			continue
		}
		isSplit := len(children) >= 2
		if !isSplit {
			k := children[0].refinementKind
			isSplit = k == RefinementKindSplit || k == RefinementKindManualSplit
		}
		if isSplit {
			summary.SplitSources++
			summary.SplitSegments += len(children)
			for _, ch := range children {
				if ch.speakerLabel != r.speakerLabel {
					summary.SpeakerFixed++
				}
			}
			continue
		}
		ch := children[0]
		effText := cmp.Or(ch.correctedText, ch.text)
		if effText != r.text {
			summary.Rewritten++
		}
		if ch.speakerLabel != r.speakerLabel {
			summary.SpeakerFixed++
		}
	}

	b, err := json.Marshal(summary)
	if err != nil {
		return RefinementSummary{}, "", fmt.Errorf("marshal refinement summary: %w", err)
	}
	summaryJSON := string(b)

	if nowStr != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET refinement_summary_json = ?, updated_at = ? WHERE id = ?
		`, summaryJSON, nowStr, sessionID); err != nil {
			return RefinementSummary{}, "", fmt.Errorf("update refinement_summary_json for %s: %w", sessionID, err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions SET refinement_summary_json = ? WHERE id = ?
		`, summaryJSON, sessionID); err != nil {
			return RefinementSummary{}, "", fmt.Errorf("update refinement_summary_json for %s: %w", sessionID, err)
		}
	}
	return summary, summaryJSON, nil
}

// ReplaceAssetRefinedSegments atomically replaces a single asset's active
// transcript_segments while lazily preserving raw_transcript_segments,
// reindexing session-wide seq, updating audio_assets.correction_done according
// to markDone, and recomputing sessions.refinement_summary_json.
func (s *Store) ReplaceAssetRefinedSegments(
	ctx context.Context,
	jobID, leaseToken, sessionID, assetID string,
	segments []TranscriptSegment,
	markDone bool,
	now time.Time,
) (SessionTranscriptSnapshot, error) {
	return s.ReplaceSessionAssetsRefinedSegments(ctx, jobID, leaseToken, sessionID, []AssetRefinedSegments{
		{
			AssetID:  assetID,
			Segments: segments,
			MarkDone: markDone,
		},
	}, now)
}

// ReplaceSessionAssetsRefinedSegments atomically replaces one or more primary
// assets' active transcript_segments in a single SQLite write transaction.
func (s *Store) ReplaceSessionAssetsRefinedSegments(
	ctx context.Context,
	jobID, leaseToken, sessionID string,
	assets []AssetRefinedSegments,
	now time.Time,
) (SessionTranscriptSnapshot, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return SessionTranscriptSnapshot{}, &ValidationError{Msg: "session_id is required"}
	}
	if len(assets) == 0 {
		return SessionTranscriptSnapshot{}, &ValidationError{Msg: "at least one asset replacement is required"}
	}
	seenAssets := make(map[string]bool, len(assets))
	for i := range assets {
		aid := strings.TrimSpace(assets[i].AssetID)
		if aid == "" {
			return SessionTranscriptSnapshot{}, &ValidationError{Msg: "asset_id is required"}
		}
		if seenAssets[aid] {
			return SessionTranscriptSnapshot{}, &ValidationError{Msg: fmt.Sprintf("duplicate asset_id %q in replacement batch", aid)}
		}
		seenAssets[aid] = true
		assets[i].AssetID = aid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	enteredAt := time.Now()
	nowUTC := now.UTC()
	var snap SessionTranscriptSnapshot
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		curNow := txNow(nowUTC, enteredAt)
		owned, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, curNow)
		if err != nil {
			return err
		}
		if owned.jobType == "transcribe" {
			if err := assertPrimaryAsset(owned); err != nil {
				return err
			}
			if len(assets) != 1 || assets[0].AssetID != owned.assetID {
				return ErrAssetSuperseded
			}
		} else if owned.sessionID != sessionID {
			return ErrSessionSnapshotStale
		}
		activeSessionID := owned.sessionID
		nowStr := FormatTimestamp(curNow)

		speakerRemapByAsset, err := resolveAllocatedSpeakerCollisionsTx(ctx, tx, activeSessionID, assets)
		if err != nil {
			return err
		}

		for _, assetReq := range assets {
			var isPrimaryOwned bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(
					SELECT 1 FROM audio_assets
					WHERE id = ? AND session_id = ? AND role = 'primary'
				)
			`, assetReq.AssetID, activeSessionID).Scan(&isPrimaryOwned); err != nil {
				return fmt.Errorf("verify asset ownership (%s/%s): %w", activeSessionID, assetReq.AssetID, err)
			}
			if !isPrimaryOwned {
				return ErrAssetSuperseded
			}

			backfillBySegID, backfillBySeq, err := ensureAssetRawSnapshotTx(ctx, tx, activeSessionID, assetReq.AssetID)
			if err != nil {
				return err
			}

			// Also capture active-row ID -> source_raw_id mappings already present in DB
			// so callers that fetched legacy active rows before calling EnsureAssetRawSnapshot
			// still resolve provenance deterministically instead of writing source_raw_id = 0.
			activeRawBySegID := make(map[int64]int64, len(backfillBySegID))
			maps.Copy(activeRawBySegID, backfillBySegID)
			aRows, err := tx.QueryContext(ctx, `
				SELECT id, source_raw_id
				FROM transcript_segments
				WHERE session_id = ? AND asset_id = ? AND source_raw_id > 0
			`, activeSessionID, assetReq.AssetID)
			if err != nil {
				return fmt.Errorf("load active source_raw_id mapping for asset %s: %w", assetReq.AssetID, err)
			}
			for aRows.Next() {
				var (
					aid int64
					rid int64
				)
				if err := aRows.Scan(&aid, &rid); err != nil {
					_ = aRows.Close()
					return fmt.Errorf("scan active source_raw_id mapping: %w", err)
				}
				activeRawBySegID[aid] = rid
			}
			if err := aRows.Err(); err != nil {
				_ = aRows.Close()
				return fmt.Errorf("iterate active source_raw_id mapping: %w", err)
			}
			if err := aRows.Close(); err != nil {
				return fmt.Errorf("close active source_raw_id mapping: %w", err)
			}

			rawByID := make(map[int64]string)
			rRows, err := tx.QueryContext(ctx, `
				SELECT id, text
				FROM raw_transcript_segments
				WHERE session_id = ? AND asset_id = ?
			`, activeSessionID, assetReq.AssetID)
			if err != nil {
				return fmt.Errorf("load raw segments for asset %s validation: %w", assetReq.AssetID, err)
			}
			for rRows.Next() {
				var (
					rid  int64
					rtxt string
				)
				if err := rRows.Scan(&rid, &rtxt); err != nil {
					_ = rRows.Close()
					return fmt.Errorf("scan raw segment for validation: %w", err)
				}
				rawByID[rid] = rtxt
			}
			if err := rRows.Err(); err != nil {
				_ = rRows.Close()
				return fmt.Errorf("iterate raw segments for validation: %w", err)
			}
			if err := rRows.Close(); err != nil {
				return fmt.Errorf("close raw segments for validation: %w", err)
			}

			normalized := make([]TranscriptSegment, len(assetReq.Segments))
			assetRemap := speakerRemapByAsset[assetReq.AssetID]
			for idx, seg := range assetReq.Segments {
				if len(assetRemap) > 0 {
					if remapped, ok := assetRemap[seg.SpeakerLabel]; ok {
						seg.SpeakerLabel = remapped
					}
				}
				if !IsValidRefinementKind(seg.RefinementKind) {
					return &ValidationError{Msg: fmt.Sprintf("invalid refinement_kind %q", seg.RefinementKind)}
				}
				if seg.StartMs < 0 || seg.EndMs < seg.StartMs {
					return &ValidationError{Msg: fmt.Sprintf("invalid segment timestamps [%d, %d]", seg.StartMs, seg.EndMs)}
				}
				if seg.SourceRawID < 0 {
					return &ValidationError{Msg: fmt.Sprintf("invalid negative source_raw_id %d", seg.SourceRawID)}
				}

				if seg.SourceRawID == 0 {
					if seg.ID > 0 {
						if rid, ok := activeRawBySegID[seg.ID]; ok {
							seg.SourceRawID = rid
						}
					} else if len(backfillBySeq) > 0 {
						if rid, ok := backfillBySeq[seg.Seq]; ok {
							seg.SourceRawID = rid
						}
					}
				}
				var (
					rawText string
					hasRaw  bool
				)
				if len(rawByID) > 0 && seg.SourceRawID <= 0 {
					return &ValidationError{Msg: fmt.Sprintf("missing or unresolved source_raw_id for replacement segment %d in session %s asset %s", idx, activeSessionID, assetReq.AssetID)}
				}
				if seg.SourceRawID > 0 {
					rawText, hasRaw = rawByID[seg.SourceRawID]
					if !hasRaw {
						return &ValidationError{Msg: fmt.Sprintf("source_raw_id %d does not belong to session %s asset %s", seg.SourceRawID, activeSessionID, assetReq.AssetID)}
					}
				}

				switch seg.RefinementKind {
				case RefinementKindRewrite, RefinementKindRewriteSpeaker:
					if hasRaw {
						if seg.Text == "" {
							seg.Text = rawText
						} else if seg.Text != rawText {
							return &ValidationError{Msg: fmt.Sprintf("refinement_kind %q must preserve raw text for source_raw_id %d", seg.RefinementKind, seg.SourceRawID)}
						}
					}
				case RefinementKindSpeakerFixed, RefinementKindManualSpeaker:
					if hasRaw && seg.Text == "" {
						seg.Text = rawText
					}
				case RefinementKindSplit, RefinementKindManualSplit:
					if strings.TrimSpace(seg.Text) == "" {
						return &ValidationError{Msg: fmt.Sprintf("refinement_kind %q requires non-empty child text", seg.RefinementKind)}
					}
					seg.CorrectedText = ""
				}
				if seg.RefinementKind == RefinementKindManualSpeaker || seg.RefinementKind == RefinementKindManualSplit {
					seg.ManualEdited = true
				}
				if strings.TrimSpace(seg.CreatedAt) == "" {
					seg.CreatedAt = nowStr
				}
				normalized[idx] = seg
			}

			if _, err := tx.ExecContext(ctx, `
				DELETE FROM transcript_segments
				WHERE session_id = ? AND asset_id = ?
			`, activeSessionID, assetReq.AssetID); err != nil {
				return fmt.Errorf("delete prior active segments for asset %s: %w", assetReq.AssetID, err)
			}

			if len(normalized) > 0 {
				stmt, err := tx.PrepareContext(ctx, `
					INSERT INTO transcript_segments (
						session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms,
						text, corrected_text, confidence, words_json,
						source_raw_id, refinement_kind, manual_edited, created_at
					) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				`)
				if err != nil {
					return fmt.Errorf("prepare refined segment insert: %w", err)
				}
				defer stmt.Close()

				for _, seg := range normalized {
					manualInt := 0
					if seg.ManualEdited {
						manualInt = 1
					}
					if _, err := stmt.ExecContext(ctx,
						activeSessionID, assetReq.AssetID, seg.Seq, seg.SpeakerLabel, seg.Channel,
						seg.StartMs, seg.EndMs, seg.Text, seg.CorrectedText, seg.Confidence, seg.WordsJSON,
						seg.SourceRawID, seg.RefinementKind, manualInt, seg.CreatedAt,
					); err != nil {
						return fmt.Errorf("insert refined segment (asset=%s seq=%d): %w", assetReq.AssetID, seg.Seq, err)
					}
				}
			}

			corrDoneInt := 0
			if assetReq.MarkDone {
				corrDoneInt = 1
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_assets SET correction_done = ? WHERE id = ?
			`, corrDoneInt, assetReq.AssetID); err != nil {
				return fmt.Errorf("update asset %s correction_done=%d: %w", assetReq.AssetID, corrDoneInt, err)
			}
		}

		if err := reindexTranscriptSegmentsTx(ctx, tx, activeSessionID); err != nil {
			return err
		}
		if _, _, err := RecomputeSessionRefinementSummaryTx(ctx, tx, activeSessionID, nowStr); err != nil {
			return err
		}
		// Zero stale talk metrics on any session_speakers label that no longer has active
		// transcript segments (e.g. after dropping the sole [我] left-track noise segment)
		// before refreshing self_participated, without importing internal/stats.
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_speakers
			SET talk_duration_ms = 0,
			    turn_count = 0,
			    talk_ratio = 0,
			    updated_at = ?
			WHERE session_id = ?
			  AND (turn_count > 0 OR talk_duration_ms > 0 OR talk_ratio > 0)
			  AND NOT EXISTS (
				SELECT 1 FROM transcript_segments ts
				WHERE ts.session_id = session_speakers.session_id
				  AND ts.speaker_label = session_speakers.speaker_label
			  )
		`, nowStr, activeSessionID); err != nil {
			return fmt.Errorf("zero vanished speaker stats after replacement (%s): %w", activeSessionID, err)
		}
		if _, err := RecomputeSessionSelfParticipatedTx(ctx, tx, activeSessionID, "", nowStr); err != nil {
			return err
		}
		if _, err := assertJobOwnedTx(ctx, tx, jobID, leaseToken, txNow(nowUTC, enteredAt)); err != nil {
			return err
		}

		selfCompletedAssetID := ""
		if len(assets) == 1 {
			selfCompletedAssetID = assets[0].AssetID
		}
		loaded, err := buildSessionTranscriptSnapshotTx(ctx, tx, activeSessionID, true, selfCompletedAssetID)
		if err != nil {
			return err
		}
		snap = loaded
		return nil
	})
	if err != nil {
		return SessionTranscriptSnapshot{}, err
	}
	return snap, nil
}

// SplitSpeakerPrefixAndNum parses canonical speaker labels (including multi-chunk
// / window prefixes such as c1_spk_2 or w0_spk_3) into prefix and numeric suffix.
func SplitSpeakerPrefixAndNum(label string) (prefix string, num int, ok bool) {
	return splitSpeakerPrefixAndNum(label)
}

func splitSpeakerPrefixAndNum(label string) (prefix string, num int, ok bool) {
	s := strings.TrimSpace(label)
	if s == "" || s == SelfSpeakerLabel {
		return "", 0, false
	}
	lower := strings.ToLower(s)
	cut := 0
	for len(lower)-cut >= 3 && (lower[cut] == 'c' || lower[cut] == 'w') {
		i := cut + 1
		for i < len(lower) && lower[i] >= '0' && lower[i] <= '9' {
			i++
		}
		if i > cut+1 && i < len(lower) && lower[i] == '_' {
			cut = i + 1
			continue
		}
		break
	}
	rest := lower[cut:]
	switch {
	case strings.HasPrefix(rest, "spk_"):
		rest = rest[len("spk_"):]
	case strings.HasPrefix(rest, "speaker_"):
		rest = rest[len("speaker_"):]
	default:
		return "", 0, false
	}
	if rest == "" {
		return "", 0, false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return "", 0, false
		}
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return "", 0, false
	}
	return s[:cut], n, true
}

// resolveAllocatedSpeakerCollisionsTx checks whether any newly minted speaker
// label in assets (AllocatedNewLabels) collided with a concurrently confirmed
// session_speakers label (confirmed_at != '') inside the active WriteTx. When a
// collision is detected, it deterministically remaps each colliding newly minted
// label to the next unused canonical speaker number while preserving chunk prefixes.
func resolveAllocatedSpeakerCollisionsTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	assets []AssetRefinedSegments,
) (map[string]map[string]string, error) {
	hasAllocated := false
	for _, a := range assets {
		if len(a.AllocatedNewLabels) > 0 {
			hasAllocated = true
			break
		}
	}
	if !hasAllocated {
		return nil, nil
	}

	confRows, err := tx.QueryContext(ctx, `
		SELECT speaker_label
		FROM session_speakers
		WHERE session_id = ? AND confirmed_at != ''
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load confirmed speakers for collision check (%s): %w", sessionID, err)
	}
	confirmedSet := make(map[string]bool)
	for confRows.Next() {
		var lbl string
		if err := confRows.Scan(&lbl); err != nil {
			_ = confRows.Close()
			return nil, fmt.Errorf("scan confirmed speaker label: %w", err)
		}
		if trimmed := strings.TrimSpace(lbl); trimmed != "" {
			confirmedSet[trimmed] = true
		}
	}
	if err := confRows.Err(); err != nil {
		_ = confRows.Close()
		return nil, fmt.Errorf("iterate confirmed speakers: %w", err)
	}
	if err := confRows.Close(); err != nil {
		return nil, fmt.Errorf("close confirmed speakers: %w", err)
	}
	if len(confirmedSet) == 0 {
		return nil, nil
	}

	hasCollision := false
	for _, a := range assets {
		for _, lbl := range a.AllocatedNewLabels {
			if confirmedSet[strings.TrimSpace(lbl)] {
				hasCollision = true
				break
			}
		}
		if hasCollision {
			break
		}
	}
	if !hasCollision {
		return nil, nil
	}

	rawRows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT speaker_label
		FROM raw_transcript_segments
		WHERE session_id = ?
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load raw speaker labels for collision check (%s): %w", sessionID, err)
	}
	rawSet := make(map[string]bool)
	for rawRows.Next() {
		var lbl string
		if err := rawRows.Scan(&lbl); err != nil {
			_ = rawRows.Close()
			return nil, fmt.Errorf("scan raw speaker label: %w", err)
		}
		if trimmed := strings.TrimSpace(lbl); trimmed != "" {
			rawSet[trimmed] = true
		}
	}
	if err := rawRows.Err(); err != nil {
		_ = rawRows.Close()
		return nil, fmt.Errorf("iterate raw speaker labels: %w", err)
	}
	if err := rawRows.Close(); err != nil {
		return nil, fmt.Errorf("close raw speaker labels: %w", err)
	}

	usedLabels := make(map[string]bool, len(confirmedSet)+len(rawSet)+8)
	maxNum := -1
	trackUsed := func(lbl string) {
		lbl = strings.TrimSpace(lbl)
		if lbl == "" {
			return
		}
		usedLabels[lbl] = true
		if _, n, ok := splitSpeakerPrefixAndNum(lbl); ok && n > maxNum {
			maxNum = n
		}
	}
	for lbl := range confirmedSet {
		trackUsed(lbl)
	}
	for lbl := range rawSet {
		trackUsed(lbl)
	}
	for _, a := range assets {
		for _, seg := range a.Segments {
			trackUsed(seg.SpeakerLabel)
		}
		for _, lbl := range a.AllocatedNewLabels {
			trackUsed(lbl)
		}
	}

	nextNum := maxNum + 1
	remaps := make(map[string]map[string]string)
	for _, a := range assets {
		sortedAlloc := slices.Clone(a.AllocatedNewLabels)
		slices.Sort(sortedAlloc)
		for _, rawLbl := range sortedAlloc {
			lbl := strings.TrimSpace(rawLbl)
			if lbl == "" || lbl == SelfSpeakerLabel || !confirmedSet[lbl] || rawSet[lbl] {
				continue
			}
			if remaps[a.AssetID] != nil {
				if _, already := remaps[a.AssetID][lbl]; already {
					continue
				}
			}
			prefix, _, _ := splitSpeakerPrefixAndNum(lbl)
			for {
				cand := fmt.Sprintf("%sspk_%d", prefix, nextNum)
				nextNum++
				if usedLabels[cand] {
					continue
				}
				usedLabels[cand] = true
				if remaps[a.AssetID] == nil {
					remaps[a.AssetID] = make(map[string]string)
				}
				remaps[a.AssetID][lbl] = cand
				break
			}
		}
	}
	return remaps, nil
}

// ReconcileStatsResult summarizes speaker/stats updates performed by
// ReconcileSessionStatsAndSpeakersTx.
type ReconcileStatsResult struct {
	StatsJSON              string
	SegmentCount           int
	DetachedVerifiedCount  int
	RemovedUnconfirmedTags []string
}

// ReconcileSessionStatsAndSpeakersTx reloads active transcript_segments for
// sessionID, runs recomputeStats (typically wrapping stats.Aggregate), updates
// session_speakers (preserving confirmed bindings and detaching zero-turn
// verified=1 embeddings instead of deleting them), cleans up unconfirmed
// zero-turn embeddings/drafts, and persists sessions.stats_json.
func ReconcileSessionStatsAndSpeakersTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	recomputeStats func(durationMs int64, segs []TranscriptSegment) (statsJSON string, speakers []SessionSpeaker, err error),
	nowStr string,
) (ReconcileStatsResult, error) {
	res := ReconcileStatsResult{
		RemovedUnconfirmedTags: []string{},
	}
	var (
		sessDurationMs int64
		curStatsJSON   string
	)
	if err := tx.QueryRowContext(ctx, `
		SELECT duration_ms, stats_json FROM sessions WHERE id = ?
	`, sessionID).Scan(&sessDurationMs, &curStatsJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return res, sql.ErrNoRows
		}
		return res, fmt.Errorf("load session %s for stats reconcile: %w", sessionID, err)
	}

	segRows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms,
		       text, corrected_text, confidence, COALESCE(words_json, ''),
		       source_raw_id, refinement_kind, manual_edited, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return res, fmt.Errorf("reload active segments for stats reconcile (%s): %w", sessionID, err)
	}
	var activeSegs []TranscriptSegment
	for segRows.Next() {
		var (
			seg             TranscriptSegment
			manualEditedInt int
		)
		if err := segRows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.WordsJSON,
			&seg.SourceRawID, &seg.RefinementKind, &manualEditedInt, &seg.CreatedAt,
		); err != nil {
			_ = segRows.Close()
			return res, fmt.Errorf("scan active segment for stats reconcile: %w", err)
		}
		seg.ManualEdited = manualEditedInt != 0
		activeSegs = append(activeSegs, seg)
	}
	if err := segRows.Err(); err != nil {
		_ = segRows.Close()
		return res, fmt.Errorf("iterate active segments for stats reconcile: %w", err)
	}
	if err := segRows.Close(); err != nil {
		return res, fmt.Errorf("close active segments for stats reconcile: %w", err)
	}
	res.SegmentCount = len(activeSegs)
	res.StatsJSON = curStatsJSON

	if recomputeStats == nil {
		return res, nil
	}

	statsJSON, computedSpeakers, err := recomputeStats(sessDurationMs, activeSegs)
	if err != nil {
		return res, fmt.Errorf("recompute stats (%s): %w", sessionID, err)
	}
	nextStatsJSON := cmp.Or(statsJSON, "{}")
	res.StatsJSON = nextStatsJSON

	type existingSpeaker struct {
		speakerID        sql.NullString
		displayName      string
		resolutionSource string
		confidence       float64
		confirmedAt      string
	}
	existing := make(map[string]existingSpeaker)
	spRows, err := tx.QueryContext(ctx, `
		SELECT speaker_label, speaker_id, display_name, resolution_source, confidence, confirmed_at
		FROM session_speakers
		WHERE session_id = ?
	`, sessionID)
	if err != nil {
		return res, fmt.Errorf("load existing session_speakers (%s): %w", sessionID, err)
	}
	for spRows.Next() {
		var (
			lbl string
			es  existingSpeaker
		)
		if err := spRows.Scan(&lbl, &es.speakerID, &es.displayName, &es.resolutionSource, &es.confidence, &es.confirmedAt); err != nil {
			_ = spRows.Close()
			return res, fmt.Errorf("scan existing session_speaker: %w", err)
		}
		existing[lbl] = es
	}
	if err := spRows.Err(); err != nil {
		_ = spRows.Close()
		return res, fmt.Errorf("iterate existing session_speakers: %w", err)
	}
	if err := spRows.Close(); err != nil {
		return res, fmt.Errorf("close existing session_speakers: %w", err)
	}

	activeComputed := make(map[string]SessionSpeaker, len(computedSpeakers))
	for _, sp := range computedSpeakers {
		lbl := strings.TrimSpace(sp.SpeakerLabel)
		if lbl == "" || sp.TurnCount <= 0 {
			continue
		}
		sp.SpeakerLabel = lbl
		activeComputed[lbl] = sp
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM session_speakers WHERE session_id = ?`, sessionID); err != nil {
		return res, fmt.Errorf("clear session_speakers (%s): %w", sessionID, err)
	}

	var selfSpeaker *Speaker
	if _, hasSelf := activeComputed[SelfSpeakerLabel]; hasSelf {
		sObj, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return res, err
		}
		selfSpeaker = &sObj
	}

	insSpStmt, err := tx.PrepareContext(ctx, `
		INSERT INTO session_speakers (
			session_id, speaker_label, speaker_id, display_name,
			talk_duration_ms, turn_count, talk_ratio,
			resolution_source, confidence, confirmed_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return res, fmt.Errorf("prepare session_speakers insert: %w", err)
	}
	defer insSpStmt.Close()

	for _, lbl := range slices.Sorted(maps.Keys(activeComputed)) {
		sp := activeComputed[lbl]
		displayName := sp.DisplayName
		resolutionSource := sp.ResolutionSource
		confidence := sp.Confidence
		confirmedAt := sp.ConfirmedAt
		var speakerID any
		if sp.SpeakerID != "" {
			speakerID = sp.SpeakerID
		}
		if prev, ok := existing[lbl]; ok {
			if prev.displayName != "" {
				displayName = prev.displayName
			}
			if prev.speakerID.Valid && speakerID == nil {
				speakerID = prev.speakerID.String
			}
			if prev.resolutionSource != "" && resolutionSource == "" {
				resolutionSource = prev.resolutionSource
			}
			if prev.confidence > 0 && confidence == 0 {
				confidence = prev.confidence
			}
			if prev.confirmedAt != "" && confirmedAt == "" {
				confirmedAt = prev.confirmedAt
			}
		}
		if lbl == SelfSpeakerLabel && selfSpeaker != nil {
			speakerID = selfSpeaker.ID
			displayName = cmp.Or(selfSpeaker.DisplayName, SelfDisplayName)
			resolutionSource = "dual_track"
			confidence = 1.0
			if confirmedAt == "" {
				confirmedAt = nowStr
			}
		}
		if _, err := insSpStmt.ExecContext(ctx,
			sessionID, lbl, speakerID, displayName,
			sp.TalkDurationMs, sp.TurnCount, sp.TalkRatio,
			resolutionSource, confidence, confirmedAt, nowStr,
		); err != nil {
			return res, fmt.Errorf("insert session_speaker %q: %w", lbl, err)
		}
	}

	// Handle previously present speaker labels whose turn_count dropped to 0.
	removedUnconfirmed := make(map[string]bool)
	for _, lbl := range slices.Sorted(maps.Keys(existing)) {
		if _, stillActive := activeComputed[lbl]; stillActive {
			continue
		}
		prev := existing[lbl]

		// Detach verified=1 voiceprint samples (session_id=NULL) so confirmed
		// gallery prototypes are never destroyed when a label's turns reach 0.
		detachRes, err := tx.ExecContext(ctx, `
			UPDATE speaker_embeddings
			SET session_id = NULL,
			    sample_start_ms = 0,
			    sample_end_ms = 0
			WHERE session_id = ? AND speaker_label = ? AND verified = 1
		`, sessionID, lbl)
		if err != nil {
			return res, fmt.Errorf("detach verified embeddings for zero-turn speaker %q: %w", lbl, err)
		}
		if n, _ := detachRes.RowsAffected(); n > 0 {
			res.DetachedVerifiedCount += int(n)
		}

		if strings.TrimSpace(prev.confirmedAt) != "" {
			var speakerID any
			if prev.speakerID.Valid {
				speakerID = prev.speakerID.String
			}
			if _, err := insSpStmt.ExecContext(ctx,
				sessionID, lbl, speakerID, prev.displayName,
				0, 0, 0.0,
				prev.resolutionSource, prev.confidence, prev.confirmedAt, nowStr,
			); err != nil {
				return res, fmt.Errorf("preserve confirmed zero-turn speaker %q: %w", lbl, err)
			}
			continue
		}

		removedUnconfirmed[lbl] = true
		res.RemovedUnconfirmedTags = append(res.RemovedUnconfirmedTags, lbl)
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM speaker_embeddings
			WHERE session_id = ? AND speaker_label = ? AND verified = 0
		`, sessionID, lbl); err != nil {
			return res, fmt.Errorf("delete unverified embeddings for removed speaker %q: %w", lbl, err)
		}
	}

	if len(removedUnconfirmed) > 0 {
		if err := deletePendingRenameDraftsForLabelsTx(ctx, tx, sessionID, removedUnconfirmed); err != nil {
			return res, err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET stats_json = ?,
		    updated_at = ?
		WHERE id = ?
	`, nextStatsJSON, nowStr, sessionID); err != nil {
		return res, fmt.Errorf("update sessions.stats_json (%s): %w", sessionID, err)
	}
	return res, nil
}

// RestoreSessionRawTranscript atomically restores a session's active
// transcript_segments from immutable raw_transcript_segments (or clears legacy
// corrected_text/manual_edited idempotently when no raw snapshot exists yet).
// Callers inject recomputeStats (e.g. wrapping stats.Aggregate) to avoid any
// db -> stats import cycle.
func (s *Store) RestoreSessionRawTranscript(
	ctx context.Context,
	sessionID string,
	recomputeStats func(durationMs int64, segs []TranscriptSegment) (statsJSON string, speakers []SessionSpeaker, err error),
	now time.Time,
) (RestoreSessionRawResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return RestoreSessionRawResult{}, &ValidationError{Msg: "session_id is required"}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStr := FormatTimestamp(now.UTC())

	var res RestoreSessionRawResult
	err := s.WriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		res, txErr = RestoreSessionRawTranscriptTx(ctx, tx, sessionID, recomputeStats, nowStr)
		return txErr
	})
	if err != nil {
		return RestoreSessionRawResult{}, err
	}
	return res, nil
}

// RestoreSessionRawTranscriptTx performs the atomic raw-transcript restore
// inside an existing WriteTx so callers (such as Service.RestoreSessionRawTranscript)
// can compose active-job checks, voiceprint resets, and semantic chunk rebuilds
// in the same transaction.
func RestoreSessionRawTranscriptTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	recomputeStats func(durationMs int64, segs []TranscriptSegment) (statsJSON string, speakers []SessionSpeaker, err error),
	nowStr string,
) (RestoreSessionRawResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return RestoreSessionRawResult{}, &ValidationError{Msg: "session_id is required"}
	}
	if strings.TrimSpace(nowStr) == "" {
		nowStr = FormatTimestamp(time.Now().UTC())
	}

	res := RestoreSessionRawResult{
		SessionID:              sessionID,
		RemovedUnconfirmedTags: []string{},
	}

	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RestoreSessionRawResult{}, sql.ErrNoRows
		}
		return RestoreSessionRawResult{}, fmt.Errorf("load session %s for raw restore: %w", sessionID, err)
	}

	rawRows, err := tx.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, COALESCE(words_json, ''), created_at
		FROM raw_transcript_segments
		WHERE session_id = ?
		ORDER BY start_ms ASC, end_ms ASC, channel ASC, seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return RestoreSessionRawResult{}, fmt.Errorf("load raw_transcript_segments for restore (%s): %w", sessionID, err)
	}
	var raws []TranscriptSegment
	for rawRows.Next() {
		var seg TranscriptSegment
		if err := rawRows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.Confidence, &seg.WordsJSON, &seg.CreatedAt,
		); err != nil {
			_ = rawRows.Close()
			return RestoreSessionRawResult{}, fmt.Errorf("scan raw_transcript_segments for restore: %w", err)
		}
		raws = append(raws, seg)
	}
	if err := rawRows.Err(); err != nil {
		_ = rawRows.Close()
		return RestoreSessionRawResult{}, fmt.Errorf("iterate raw_transcript_segments for restore: %w", err)
	}
	if err := rawRows.Close(); err != nil {
		return RestoreSessionRawResult{}, fmt.Errorf("close raw_transcript_segments for restore: %w", err)
	}

	if len(raws) > 0 {
		rawAssetSet := make(map[string]bool)
		var rawAssetIDs []string
		for _, r := range raws {
			if !rawAssetSet[r.AssetID] {
				rawAssetSet[r.AssetID] = true
				rawAssetIDs = append(rawAssetIDs, r.AssetID)
			}
		}
		slices.Sort(rawAssetIDs)
		for _, aid := range rawAssetIDs {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM transcript_segments
				WHERE session_id = ? AND asset_id = ?
			`, sessionID, aid); err != nil {
				return RestoreSessionRawResult{}, fmt.Errorf("delete active segments for raw restore (asset=%s): %w", aid, err)
			}
		}

		insStmt, err := tx.PrepareContext(ctx, `
			INSERT INTO transcript_segments (
				session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms,
				text, corrected_text, confidence, words_json,
				source_raw_id, refinement_kind, manual_edited, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, '', 0, ?)
		`)
		if err != nil {
			return RestoreSessionRawResult{}, fmt.Errorf("prepare raw restore segment insert: %w", err)
		}
		defer insStmt.Close()

		for _, r := range raws {
			if _, err := insStmt.ExecContext(ctx,
				sessionID, r.AssetID, r.Seq, r.SpeakerLabel, r.Channel,
				r.StartMs, r.EndMs, r.Text, r.Confidence, r.WordsJSON,
				r.ID, r.CreatedAt,
			); err != nil {
				return RestoreSessionRawResult{}, fmt.Errorf("insert restored raw segment %d: %w", r.ID, err)
			}
		}

		// Also clear any legacy edits on unsnapshotted sibling assets if present.
		if _, err := tx.ExecContext(ctx, `
			UPDATE transcript_segments
			SET corrected_text = '', refinement_kind = '', manual_edited = 0
			WHERE session_id = ?
			  AND source_raw_id = 0
			  AND (corrected_text != '' OR refinement_kind != '' OR manual_edited != 0)
		`, sessionID); err != nil {
			return RestoreSessionRawResult{}, fmt.Errorf("clear unsnapshotted legacy edits during restore: %w", err)
		}

		if err := reindexTranscriptSegmentsTx(ctx, tx, sessionID); err != nil {
			return RestoreSessionRawResult{}, err
		}
		res.RestoredFromRaw = true
	} else {
		if _, err := tx.ExecContext(ctx, `
			UPDATE transcript_segments
			SET corrected_text = '', refinement_kind = '', manual_edited = 0
			WHERE session_id = ?
			  AND (corrected_text != '' OR refinement_kind != '' OR manual_edited != 0)
		`, sessionID); err != nil {
			return RestoreSessionRawResult{}, fmt.Errorf("clear legacy corrected_text during restore (%s): %w", sessionID, err)
		}
	}

	recRes, err := ReconcileSessionStatsAndSpeakersTx(ctx, tx, sessionID, recomputeStats, nowStr)
	if err != nil {
		return RestoreSessionRawResult{}, err
	}
	res.SegmentCount = recRes.SegmentCount
	res.DetachedVerifiedCount = recRes.DetachedVerifiedCount
	res.RemovedUnconfirmedTags = recRes.RemovedUnconfirmedTags

	if _, err := tx.ExecContext(ctx, `
		UPDATE sessions
		SET refinement_summary_json = '',
		    updated_at = ?
		WHERE id = ?
	`, nowStr, sessionID); err != nil {
		return RestoreSessionRawResult{}, fmt.Errorf("clear refinement_summary_json after raw restore (%s): %w", sessionID, err)
	}

	participated, err := RecomputeSessionSelfParticipatedTx(ctx, tx, sessionID, "", nowStr)
	if err != nil {
		return RestoreSessionRawResult{}, err
	}
	res.SelfParticipated = participated
	return res, nil
}

func deletePendingRenameDraftsForLabelsTx(ctx context.Context, tx *sql.Tx, sessionID string, labels map[string]bool) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, payload_json
		FROM edit_drafts
		WHERE session_id = ?
		  AND edit_type = 'rename_speaker'
		  AND status = 'pending_review'
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query pending rename drafts for orphan cleanup (%s): %w", sessionID, err)
	}
	var deleteIDs []string
	for rows.Next() {
		var id, payloadJSON string
		if err := rows.Scan(&id, &payloadJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan pending rename draft: %w", err)
		}
		var payload struct {
			SpeakerLabel string `json:"speaker_label"`
		}
		if err := json.Unmarshal([]byte(payloadJSON), &payload); err == nil {
			if labels[strings.TrimSpace(payload.SpeakerLabel)] {
				deleteIDs = append(deleteIDs, id)
			}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate pending rename drafts: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close pending rename drafts: %w", err)
	}
	for _, id := range deleteIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM edit_drafts WHERE id = ?`, id); err != nil {
			return fmt.Errorf("delete orphan pending rename draft %s: %w", id, err)
		}
	}
	return nil
}
