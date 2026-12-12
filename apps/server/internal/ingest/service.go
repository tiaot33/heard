package ingest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	rolePrimary         = "primary"
	roleBackup          = "backup"
	layoutDualMeRemote  = "dual_me_remote"
	pointProximityRange = 30 * time.Second
)

var allowedExtensions = map[string]string{
	".wav":  "wav",
	".opus": "opus",
	".ogg":  "ogg_opus",
	".m4a":  "m4a",
	".mp3":  "mp3",
	".flac": "flac",
}

var codecToExtension = map[string]string{
	"wav":      ".wav",
	"opus":     ".opus",
	"ogg_opus": ".ogg",
	"m4a":      ".m4a",
	"mp3":      ".mp3",
	"flac":     ".flac",
}

type Result struct {
	JobID        string `json:"job_id"`
	SessionID    string `json:"session_id"`
	AssetID      string `json:"asset_id"`
	Role         string `json:"role"`
	Deduplicated bool   `json:"deduplicated"`
	Status       string `json:"status"`
}

// StagedFile represents an incoming audio payload streamed to a temporary file
// under archive/.tmp while computing its SHA-256 hash.
type StagedFile struct {
	TempPath         string
	SHA256           string
	ByteSize         int64
	OriginalFilename string
	consumed         bool
}

func (f *StagedFile) Cleanup() {
	if f == nil || f.consumed || f.TempPath == "" {
		return
	}
	_ = os.Remove(f.TempPath)
	f.consumed = true
}

type Service struct {
	store      *db.Store
	archiveDir string
	tmpDir     string
	logger     *slog.Logger
	now        func() time.Time
}

func NewService(store *db.Store, archiveDir string, logger *slog.Logger) (*Service, error) {
	if store == nil {
		return nil, errors.New("store is required")
	}
	if strings.TrimSpace(archiveDir) == "" {
		return nil, errors.New("archive directory is required")
	}
	absArchive, err := filepath.Abs(archiveDir)
	if err != nil {
		return nil, fmt.Errorf("resolve archive dir: %w", err)
	}
	tmpDir := filepath.Join(absArchive, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("create archive temp dir: %w", err)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		store:      store,
		archiveDir: absArchive,
		tmpDir:     tmpDir,
		logger:     logger,
		now:        func() time.Time { return time.Now().UTC() },
	}, nil
}

// StageStream streams r directly to a temporary file in archive/.tmp while
// hashing it with SHA-256 (avoiding loading the full audio payload into RAM).
func (s *Service) StageStream(r io.Reader, originalFilename string) (*StagedFile, error) {
	if err := os.MkdirAll(s.tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure archive tmp dir: %w", err)
	}
	tmpFile, err := os.CreateTemp(s.tmpDir, "upload-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp upload file: %w", err)
	}
	tmpPath := tmpFile.Name()
	success := false
	defer func() {
		if !success {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmpFile, hasher), r)
	if err != nil {
		return nil, fmt.Errorf("stream audio payload: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp upload file: %w", err)
	}

	success = true
	return &StagedFile{
		TempPath:         tmpPath,
		SHA256:           hex.EncodeToString(hasher.Sum(nil)),
		ByteSize:         n,
		OriginalFilename: sanitizeOriginalFilename(originalFilename),
	}, nil
}

// IngestStream validates meta, streams audio to temp storage, verifies SHA-256,
// archives atomically, deduplicates, and merges overlapping cross-device sessions.
func (s *Service) IngestStream(ctx context.Context, meta Meta, originalFilename string, r io.Reader) (Result, error) {
	if err := meta.Validate(); err != nil {
		return Result{}, err
	}
	staged, err := s.StageStream(r, originalFilename)
	if err != nil {
		return Result{}, err
	}
	defer staged.Cleanup()
	return s.IngestStaged(ctx, meta, staged)
}

func (s *Service) IngestStaged(ctx context.Context, meta Meta, staged *StagedFile) (Result, error) {
	if err := meta.Validate(); err != nil {
		return Result{}, err
	}
	if staged == nil || staged.TempPath == "" {
		return Result{}, validationErrorf("audio payload is required")
	}
	if staged.ByteSize <= 0 {
		return Result{}, validationErrorf("audio payload must not be empty")
	}
	if staged.SHA256 != meta.SHA256 {
		return Result{}, validationErrorf("sha256 mismatch: expected %s, got %s", meta.SHA256, staged.SHA256)
	}

	ext, codec, err := resolveSafeExtension(staged.OriginalFilename, meta.Codec)
	if err != nil {
		return Result{}, err
	}
	if meta.Codec == "" {
		meta.Codec = codec
	}

	startTime, err := time.Parse(time.RFC3339Nano, meta.StartedAt)
	if err != nil {
		return Result{}, validationErrorf("invalid started_at: %v", err)
	}
	startTime = startTime.UTC()

	// Probe audio if duration or sample rate is omitted so timeline overlap merge works accurately.
	if (meta.EndedAt == "" && (meta.DurationMs == nil || *meta.DurationMs == 0)) || meta.SampleRateHz == nil {
		if probe, probeErr := ProbeAudio(ctx, staged.TempPath); probeErr == nil {
			if meta.DurationMs == nil && probe.DurationMs > 0 {
				meta.DurationMs = new(probe.DurationMs)
			}
			if meta.SampleRateHz == nil && probe.SampleRateHz >= 8000 {
				meta.SampleRateHz = new(probe.SampleRateHz)
			}
		}
	}

	var endTime time.Time
	switch {
	case meta.EndedAt != "":
		parsed, err := time.Parse(time.RFC3339Nano, meta.EndedAt)
		if err != nil {
			return Result{}, validationErrorf("invalid ended_at: %v", err)
		}
		endTime = parsed.UTC()
	case meta.DurationMs != nil && *meta.DurationMs > 0:
		endTime = startTime.Add(time.Duration(*meta.DurationMs) * time.Millisecond)
	default:
		endTime = startTime
	}

	durationMs := meta.EffectiveDurationMs()
	if durationMs == 0 && endTime.After(startTime) {
		durationMs = endTime.Sub(startTime).Milliseconds()
	}

	metaBytes, err := json.Marshal(meta)
	if err != nil {
		return Result{}, fmt.Errorf("marshal meta json: %w", err)
	}

	yyyy := startTime.Format("2006")
	mm := startTime.Format("01")
	archiveFilename := meta.SHA256 + ext
	finalDiskPath := filepath.Join(s.archiveDir, yyyy, mm, archiveFilename)
	storagePath := path.Join("archive", yyyy, mm, archiveFilename)

	var (
		res       Result
		placedNew bool
	)

	err = s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		if existing, ok, err := lookupExistingBySHA256(ctx, tx, meta.SHA256); err != nil {
			return err
		} else if ok {
			res = existing
			return nil
		}

		moved, err := placeArchiveFile(staged.TempPath, finalDiskPath)
		if err != nil {
			return err
		}
		staged.consumed = true
		placedNew = moved

		nowStr := s.now().UTC().Format(time.RFC3339)
		assetID := uuid.NewV7().String()
		isFinalInt := 0
		if meta.EffectiveIsFinalChunk() {
			isFinalInt = 1
		}

		matched, err := findMatchingSession(ctx, tx, meta.SessionClientID, startTime, endTime)
		if err != nil {
			return err
		}

		if matched == nil {
			sessionID := uuid.NewV7().String()
			tagsJSON := marshalTags(meta.Tags)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (
					id, session_client_id, title, source_type, source_app, device_name,
					started_at, ended_at, duration_ms, primary_asset_id, status,
					tags_json, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?)
			`,
				sessionID, nullIfEmpty(meta.SessionClientID), meta.TitleHint,
				meta.SourceType, meta.SourceApp, meta.DeviceName,
				formatTime(startTime), formatTime(endTime), durationMs,
				assetID, tagsJSON, nowStr, nowStr,
			); err != nil {
				return fmt.Errorf("insert session: %w", err)
			}

			if err := insertAudioAsset(ctx, tx, assetInsert{
				id:               assetID,
				sessionID:        sessionID,
				role:             rolePrimary,
				meta:             meta,
				isFinalChunk:     isFinalInt,
				startTime:        startTime,
				endTime:          endTime,
				durationMs:       durationMs,
				byteSize:         staged.ByteSize,
				storagePath:      storagePath,
				originalFilename: staged.OriginalFilename,
				metaJSON:         string(metaBytes),
				createdAt:        nowStr,
			}); err != nil {
				return err
			}

			jobID, err := insertJob(ctx, tx, sessionID, assetID, nowStr)
			if err != nil {
				return err
			}

			res = Result{
				JobID:        jobID,
				SessionID:    sessionID,
				AssetID:      assetID,
				Role:         rolePrimary,
				Deduplicated: false,
				Status:       "queued",
			}
			return nil
		}

		// Attach to matched existing session with cross-device role precedence.
		role, needNewJob, demoteNonDual, err := decideMergedRole(ctx, tx, matched, meta)
		if err != nil {
			return err
		}

		if demoteNonDual {
			if _, err := tx.ExecContext(ctx, `
				UPDATE audio_assets
				SET role = 'backup'
				WHERE session_id = ? AND role = 'primary' AND channel_layout != ?
			`, matched.ID, layoutDualMeRemote); err != nil {
				return fmt.Errorf("demote prior primary assets: %w", err)
			}
		}

		if err := insertAudioAsset(ctx, tx, assetInsert{
			id:               assetID,
			sessionID:        matched.ID,
			role:             role,
			meta:             meta,
			isFinalChunk:     isFinalInt,
			startTime:        startTime,
			endTime:          endTime,
			durationMs:       durationMs,
			byteSize:         staged.ByteSize,
			storagePath:      storagePath,
			originalFilename: staged.OriginalFilename,
			metaJSON:         string(metaBytes),
			createdAt:        nowStr,
		}); err != nil {
			return err
		}

		mergedStart := matched.StartTime
		if startTime.Before(mergedStart) {
			mergedStart = startTime
		}
		mergedEnd := matched.EndTime
		if endTime.After(mergedEnd) {
			mergedEnd = endTime
		}
		mergedDuration := max(matched.DurationMs, mergedEnd.Sub(mergedStart).Milliseconds())

		primaryAssetID := matched.PrimaryAssetID
		sourceType := matched.SourceType
		sourceApp := matched.SourceApp
		deviceName := matched.DeviceName
		title := matched.Title
		status := matched.Status
		sessionClientID := matched.SessionClientID

		if title == "" && meta.TitleHint != "" {
			title = meta.TitleHint
		}
		if demoteNonDual {
			primaryAssetID = assetID
			sourceType = meta.SourceType
			sourceApp = cmp.Or(meta.SourceApp, sourceApp)
			deviceName = cmp.Or(meta.DeviceName, deviceName)
			sessionClientID = cmp.Or(meta.SessionClientID, sessionClientID)
			status = "queued"
		} else {
			sourceApp = cmp.Or(sourceApp, meta.SourceApp)
			deviceName = cmp.Or(deviceName, meta.DeviceName)
		}

		mergedTags := mergeTagsJSON(matched.TagsJSON, meta.Tags)

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET session_client_id = ?, title = ?, source_type = ?, source_app = ?, device_name = ?,
			    started_at = ?, ended_at = ?, duration_ms = ?, primary_asset_id = ?,
			    status = ?, tags_json = ?, updated_at = ?
			WHERE id = ?
		`,
			nullIfEmpty(sessionClientID), title, sourceType, sourceApp, deviceName,
			formatTime(mergedStart), formatTime(mergedEnd), mergedDuration, primaryAssetID,
			status, mergedTags, nowStr, matched.ID,
		); err != nil {
			return fmt.Errorf("update merged session: %w", err)
		}

		var jobID, jobStatus string
		if needNewJob {
			jobID, err = insertJob(ctx, tx, matched.ID, assetID, nowStr)
			if err != nil {
				return err
			}
			jobStatus = "queued"
		} else {
			jobID, jobStatus, err = lookupSessionPrimaryJob(ctx, tx, matched.ID, primaryAssetID)
			if err != nil {
				return err
			}
		}

		res = Result{
			JobID:        jobID,
			SessionID:    matched.ID,
			AssetID:      assetID,
			Role:         role,
			Deduplicated: false,
			Status:       jobStatus,
		}
		return nil
	})

	if err != nil {
		if placedNew {
			_ = os.Remove(finalDiskPath)
		}
		// Handle cross-process UNIQUE(sha256) race gracefully by returning the existing asset.
		if isUniqueSHA256Error(err) {
			if existing, ok, lookupErr := s.lookupExistingReadOnly(ctx, meta.SHA256); lookupErr == nil && ok {
				return existing, nil
			}
		}
		return Result{}, err
	}

	return res, nil
}

func (s *Service) GetJob(ctx context.Context, jobID string) (db.Job, error) {
	return s.store.GetJob(ctx, jobID)
}

type sessionRecord struct {
	ID              string
	SessionClientID string
	Title           string
	SourceType      string
	SourceApp       string
	DeviceName      string
	StartTime       time.Time
	EndTime         time.Time
	DurationMs      int64
	PrimaryAssetID  string
	Status          string
	TagsJSON        string
}

func findMatchingSession(ctx context.Context, tx *sql.Tx, clientID string, start, end time.Time) (*sessionRecord, error) {
	if clientID != "" {
		rec, ok, err := querySessionByClientID(ctx, tx, clientID)
		if err != nil {
			return nil, err
		}
		if ok {
			return &rec, nil
		}
	}

	// Pre-filter candidate sessions with a +/-2m margin (covering sub-second
	// lexicographical differences and point proximity), then apply exact
	// Go time.Time overlap semantics.
	minEnded := formatTime(start.Add(-2 * time.Minute))
	maxStarted := formatTime(end.Add(2 * time.Minute))

	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(session_client_id, ''), title, source_type, source_app, device_name,
		       started_at, ended_at, duration_ms, COALESCE(primary_asset_id, ''), status, tags_json
		FROM sessions
		WHERE started_at <= ? AND ended_at >= ?
		ORDER BY started_at DESC
	`, maxStarted, minEnded)
	if err != nil {
		return nil, fmt.Errorf("query candidate sessions: %w", err)
	}
	defer rows.Close()

	var (
		best        *sessionRecord
		bestOverlap time.Duration = -1
	)
	for rows.Next() {
		var (
			rec            sessionRecord
			started, ended string
		)
		if err := rows.Scan(
			&rec.ID, &rec.SessionClientID, &rec.Title, &rec.SourceType, &rec.SourceApp, &rec.DeviceName,
			&started, &ended, &rec.DurationMs, &rec.PrimaryAssetID, &rec.Status, &rec.TagsJSON,
		); err != nil {
			return nil, fmt.Errorf("scan candidate session: %w", err)
		}
		st, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			continue
		}
		et, err := time.Parse(time.RFC3339Nano, ended)
		if err != nil {
			et = st.Add(time.Duration(rec.DurationMs) * time.Millisecond)
		}
		rec.StartTime = st.UTC()
		rec.EndTime = et.UTC()

		overlap, ok := intervalsOverlap(start, end, rec.StartTime, rec.EndTime)
		if !ok {
			continue
		}
		if best == nil || overlap > bestOverlap {
			candidate := rec
			best = &candidate
			bestOverlap = overlap
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate candidate sessions: %w", err)
	}
	return best, nil
}

func querySessionByClientID(ctx context.Context, tx *sql.Tx, clientID string) (sessionRecord, bool, error) {
	var (
		rec            sessionRecord
		started, ended string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, COALESCE(session_client_id, ''), title, source_type, source_app, device_name,
		       started_at, ended_at, duration_ms, COALESCE(primary_asset_id, ''), status, tags_json
		FROM sessions
		WHERE session_client_id = ?
		LIMIT 1
	`, clientID).Scan(
		&rec.ID, &rec.SessionClientID, &rec.Title, &rec.SourceType, &rec.SourceApp, &rec.DeviceName,
		&started, &ended, &rec.DurationMs, &rec.PrimaryAssetID, &rec.Status, &rec.TagsJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRecord{}, false, nil
	}
	if err != nil {
		return sessionRecord{}, false, fmt.Errorf("query session by client id: %w", err)
	}
	st, err := time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return sessionRecord{}, false, fmt.Errorf("parse session started_at: %w", err)
	}
	et, err := time.Parse(time.RFC3339Nano, ended)
	if err != nil {
		et = st.Add(time.Duration(rec.DurationMs) * time.Millisecond)
	}
	rec.StartTime = st.UTC()
	rec.EndTime = et.UTC()
	return rec, true, nil
}

func intervalsOverlap(aStart, aEnd, bStart, bEnd time.Time) (time.Duration, bool) {
	aPos := aEnd.After(aStart)
	bPos := bEnd.After(bStart)

	switch {
	case aPos && bPos:
		if aStart.Before(bEnd) && bStart.Before(aEnd) {
			lo := aStart
			if bStart.After(lo) {
				lo = bStart
			}
			hi := aEnd
			if bEnd.Before(hi) {
				hi = bEnd
			}
			return hi.Sub(lo), true
		}
		return 0, false
	case aPos && !bPos:
		if !bStart.Before(aStart) && !bStart.After(aEnd) {
			return 0, true
		}
		return 0, false
	case !aPos && bPos:
		if !aStart.Before(bStart) && !aStart.After(bEnd) {
			return 0, true
		}
		return 0, false
	default:
		diff := aStart.Sub(bStart)
		if diff < 0 {
			diff = -diff
		}
		if diff <= pointProximityRange {
			return pointProximityRange - diff, true
		}
		return 0, false
	}
}

func decideMergedRole(ctx context.Context, tx *sql.Tx, session *sessionRecord, meta Meta) (role string, needNewJob bool, demoteNonDual bool, err error) {
	var hasDualPrimary bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM audio_assets
			WHERE session_id = ? AND role = 'primary' AND channel_layout = ?
		)
	`, session.ID, layoutDualMeRemote).Scan(&hasDualPrimary); err != nil {
		return "", false, false, fmt.Errorf("check dual primary asset: %w", err)
	}

	incomingDual := meta.ChannelLayout == layoutDualMeRemote

	// Multi-chunk continuation for the same client session ID.
	if meta.SessionClientID != "" && meta.SessionClientID == session.SessionClientID {
		if incomingDual || !hasDualPrimary {
			return rolePrimary, true, !hasDualPrimary && incomingDual, nil
		}
		return roleBackup, false, false, nil
	}

	if incomingDual && !hasDualPrimary {
		// Desktop dual arrived after external mono: promote dual to primary and demote mono to backup.
		return rolePrimary, true, true, nil
	}
	// Either desktop dual is already primary, or another non-dual recording overlaps an existing primary.
	return roleBackup, false, false, nil
}

type assetInsert struct {
	id               string
	sessionID        string
	role             string
	meta             Meta
	isFinalChunk     int
	startTime        time.Time
	endTime          time.Time
	durationMs       int64
	byteSize         int64
	storagePath      string
	originalFilename string
	metaJSON         string
	createdAt        string
}

func insertAudioAsset(ctx context.Context, tx *sql.Tx, a assetInsert) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, session_client_id, chunk_index, is_final_chunk, role,
			source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
			started_at, ended_at, duration_ms, sha256, byte_size, storage_path,
			original_filename, meta_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		a.id, a.sessionID, nullIfEmpty(a.meta.SessionClientID), a.meta.EffectiveChunkIndex(), a.isFinalChunk, a.role,
		a.meta.SourceType, a.meta.SourceApp, a.meta.DeviceName, a.meta.ChannelLayout, a.meta.EffectiveSampleRateHz(), a.meta.Codec,
		formatTime(a.startTime), formatTime(a.endTime), a.durationMs, a.meta.SHA256, a.byteSize, a.storagePath,
		a.originalFilename, a.metaJSON, a.createdAt,
	)
	if err != nil {
		return fmt.Errorf("insert audio asset: %w", err)
	}
	return nil
}

func insertJob(ctx context.Context, tx *sql.Tx, sessionID, assetID, nowStr string) (string, error) {
	jobID := uuid.NewV7().String()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (
			id, session_id, asset_id, job_type, status, stage,
			attempts, max_attempts, created_at, updated_at
		) VALUES (?, ?, ?, 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, jobID, sessionID, assetID, nowStr, nowStr); err != nil {
		return "", fmt.Errorf("insert job: %w", err)
	}
	return jobID, nil
}

func lookupExistingBySHA256(ctx context.Context, tx *sql.Tx, hash string) (Result, bool, error) {
	var (
		assetID, sessionID, role string
		primaryAssetID           string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT a.id, a.session_id, a.role, COALESCE(s.primary_asset_id, '')
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.sha256 = ?
	`, hash).Scan(&assetID, &sessionID, &role, &primaryAssetID)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, fmt.Errorf("lookup existing asset by sha256: %w", err)
	}

	jobID, status, err := lookupAssetOrSessionJob(ctx, tx, sessionID, assetID, primaryAssetID)
	if err != nil {
		return Result{}, false, err
	}
	return Result{
		JobID:        jobID,
		SessionID:    sessionID,
		AssetID:      assetID,
		Role:         role,
		Deduplicated: true,
		Status:       status,
	}, true, nil
}

func (s *Service) lookupExistingReadOnly(ctx context.Context, hash string) (Result, bool, error) {
	var (
		assetID, sessionID, role string
		primaryAssetID           string
	)
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT a.id, a.session_id, a.role, COALESCE(s.primary_asset_id, '')
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.sha256 = ?
	`, hash).Scan(&assetID, &sessionID, &role, &primaryAssetID)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, err
	}

	var jobID, status string
	err = s.store.Reader().QueryRowContext(ctx, `
		SELECT id, status FROM jobs
		WHERE asset_id = ? OR asset_id = ?
		ORDER BY CASE WHEN asset_id = ? THEN 0 ELSE 1 END, created_at DESC
		LIMIT 1
	`, assetID, primaryAssetID, assetID).Scan(&jobID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		status = "queued"
	} else if err != nil {
		return Result{}, false, err
	}
	return Result{
		JobID:        jobID,
		SessionID:    sessionID,
		AssetID:      assetID,
		Role:         role,
		Deduplicated: true,
		Status:       status,
	}, true, nil
}

func lookupAssetOrSessionJob(ctx context.Context, tx *sql.Tx, sessionID, assetID, primaryAssetID string) (string, string, error) {
	var jobID, status string
	err := tx.QueryRowContext(ctx, `
		SELECT id, status FROM jobs
		WHERE asset_id = ?
		ORDER BY created_at DESC
		LIMIT 1
	`, assetID).Scan(&jobID, &status)
	if err == nil {
		return jobID, status, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("lookup job by asset id: %w", err)
	}
	return lookupSessionPrimaryJob(ctx, tx, sessionID, primaryAssetID)
}

func lookupSessionPrimaryJob(ctx context.Context, tx *sql.Tx, sessionID, primaryAssetID string) (string, string, error) {
	var jobID, status string
	err := tx.QueryRowContext(ctx, `
		SELECT id, status FROM jobs
		WHERE session_id = ? AND (? = '' OR asset_id = ?)
		ORDER BY created_at DESC
		LIMIT 1
	`, sessionID, primaryAssetID, primaryAssetID).Scan(&jobID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "queued", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("lookup session primary job: %w", err)
	}
	return jobID, status, nil
}

// placeArchiveFile moves src to dst atomically without overwriting an existing archive file.
// It returns true if dst was newly created by this call.
func placeArchiveFile(src, dst string) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, fmt.Errorf("create archive partition dir: %w", err)
	}
	if _, err := os.Stat(dst); err == nil {
		_ = os.Remove(src)
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat archive destination: %w", err)
	}

	if err := os.Rename(src, dst); err != nil {
		return false, fmt.Errorf("move audio to archive: %w", err)
	}
	return true, nil
}

func resolveSafeExtension(originalFilename, codec string) (string, string, error) {
	ext := strings.ToLower(filepath.Ext(filepath.Base(originalFilename)))
	if inferredCodec, ok := allowedExtensions[ext]; ok {
		return ext, cmp.Or(codec, inferredCodec), nil
	}
	if mappedExt, ok := codecToExtension[codec]; ok {
		return mappedExt, codec, nil
	}
	return "", "", validationErrorf("unsupported audio file extension %q and codec %q", ext, codec)
}

func sanitizeOriginalFilename(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "." || base == "/" || base == string(filepath.Separator) {
		return ""
	}
	return base
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func marshalTags(tags []string) string {
	if len(tags) == 0 {
		return "[]"
	}
	b, err := json.Marshal(tags)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func mergeTagsJSON(existingJSON string, incoming []string) string {
	if len(incoming) == 0 {
		return cmp.Or(existingJSON, "[]")
	}
	var merged []string
	_ = json.Unmarshal([]byte(existingJSON), &merged)
	for _, tag := range incoming {
		if tag != "" && !slices.Contains(merged, tag) {
			merged = append(merged, tag)
		}
	}
	return marshalTags(merged)
}

func isUniqueSHA256Error(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") && strings.Contains(msg, "audio_assets.sha256")
}
