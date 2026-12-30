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
	ASRProvider          string
	CorrectionMode       string
	SelfParticipated     bool
	CreatedAt            string
	UpdatedAt            string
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
	WordsJSON string
	CreatedAt string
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
	Speakers              []SessionSpeaker
	Drafts                []EditDraft
	ReplacePipelineDrafts bool
	RequireCorrection     bool
	UpdateSummary         bool
	UpdateKind            bool
	Kind                  string
	DurationMs            int64
	Summary               string
	KeyConclusionsJSON    string
	NewTags               []string
	StatsJSON             string
	Now                   time.Time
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
		       asr_provider, correction_mode, self_participated,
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
		       asr_provider, correction_mode, self_participated,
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
		&sess.ASRProvider, &sess.CorrectionMode, &selfParticipated,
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
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, COALESCE(words_json, ''), created_at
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
		var seg TranscriptSegment
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel,
			&seg.Channel, &seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.WordsJSON, &seg.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan asset transcript segment: %w", err)
		}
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
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY seq ASC, id ASC
	`, sessionID)
	if err != nil {
		return false, nil, "", fmt.Errorf("query segments for snapshot: %w", err)
	}
	var segs []TranscriptSegment
	for sRows.Next() {
		var seg TranscriptSegment
		if err := sRows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.CreatedAt,
		); err != nil {
			_ = sRows.Close()
			return false, nil, "", fmt.Errorf("scan segment for snapshot: %w", err)
		}
		fmt.Fprintf(h, "seg|%d|%s|%d|%s|%s|%d|%d|%s|%s\n",
			seg.ID, seg.AssetID, seg.Seq, seg.SpeakerLabel, seg.Channel, seg.StartMs, seg.EndMs, seg.Text, seg.CorrectedText)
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
	enteredAt := time.Now()
	nowUTC := p.Now.UTC()
	return s.WriteTx(ctx, func(tx *sql.Tx) error {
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
		if len(p.Speakers) > 0 {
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
		if err := ClearVoiceprintAttemptsTx(ctx, tx, p.SessionID); err != nil {
			return err
		}
		if _, err := RecomputeSessionSelfParticipatedTx(ctx, tx, p.SessionID, "", nowStr); err != nil {
			return err
		}
		if err := ReconcileSessionDuplicatesTx(ctx, tx, p.SessionID, nowStr); err != nil {
			return err
		}
		return nil
	})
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
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at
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
		var seg TranscriptSegment
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.CreatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, seg)
	}
	return out, rows.Err()
}

// ListTranscriptSegmentsWithWords returns a session's transcript segments including
// optional word-level timestamps (words_json) bound to raw text.
func (s *Store) ListTranscriptSegmentsWithWords(ctx context.Context, sessionID string) ([]TranscriptSegment, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, COALESCE(words_json, ''), created_at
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
		var seg TranscriptSegment
		if err := rows.Scan(
			&seg.ID, &seg.SessionID, &seg.AssetID, &seg.Seq, &seg.SpeakerLabel, &seg.Channel,
			&seg.StartMs, &seg.EndMs, &seg.Text, &seg.CorrectedText, &seg.Confidence, &seg.WordsJSON, &seg.CreatedAt,
		); err != nil {
			return nil, err
		}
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
