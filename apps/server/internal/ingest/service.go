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
	"strconv"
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
	staleTempFileAge    = time.Hour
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

type StreamReadError struct {
	Err error
}

func (e *StreamReadError) Error() string { return e.Err.Error() }
func (e *StreamReadError) Unwrap() error { return e.Err }

type Result struct {
	JobID        string `json:"job_id"`
	SessionID    string `json:"session_id"`
	AssetID      string `json:"asset_id"`
	Role         string `json:"role"`
	Deduplicated bool   `json:"deduplicated"`
	Status       string `json:"status"`
}

type IngestOptions struct {
	DisableTimeOverlapMerge bool
	PullSyncSource          string
	PullSyncExternalID      string
}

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

func (s *Service) SweepStaleTempFiles() {
	entries, err := os.ReadDir(s.tmpDir)
	if err != nil {
		return
	}
	now := s.now()
	selfPID := os.Getpid()
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "upload-") || !strings.HasSuffix(name, ".tmp") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		if !shouldSweepTempUpload(name, info.ModTime(), now, selfPID) {
			continue
		}
		if err := os.Remove(filepath.Join(s.tmpDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logger.Warn("failed removing stale upload temp file", "file", name, "err", err)
		}
	}
}

func shouldSweepTempUpload(name string, modTime, now time.Time, selfPID int) bool {
	if rest, ok := strings.CutPrefix(name, "upload-pid"); ok {
		pidStr, _, hasDash := strings.Cut(rest, "-")
		if hasDash {
			if pid, err := strconv.Atoi(pidStr); err == nil && pid > 0 {
				if pid == selfPID {
					return false
				}
				return !isProcessAlive(pid)
			}
		}
	}
	return now.Sub(modTime) >= staleTempFileAge
}

func (s *Service) StageStream(r io.Reader, originalFilename string) (*StagedFile, error) {
	if err := os.MkdirAll(s.tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure archive tmp dir: %w", err)
	}
	pattern := fmt.Sprintf("upload-pid%d-*.tmp", os.Getpid())
	tmpFile, err := os.CreateTemp(s.tmpDir, pattern)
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
	var (
		total int64
		buf   [32 * 1024]byte
	)
	for {
		nr, readErr := r.Read(buf[:])
		if nr > 0 {
			chunk := buf[:nr]
			nw, writeErr := tmpFile.Write(chunk)
			if writeErr != nil {
				return nil, fmt.Errorf("write temp upload file: %w", writeErr)
			}
			if nw != nr {
				return nil, fmt.Errorf("write temp upload file: %w", io.ErrShortWrite)
			}
			_, _ = hasher.Write(chunk)
			total += int64(nr)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, &StreamReadError{Err: fmt.Errorf("read audio stream: %w", readErr)}
		}
	}

	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp upload file: %w", err)
	}

	success = true
	return &StagedFile{
		TempPath:         tmpPath,
		SHA256:           hex.EncodeToString(hasher.Sum(nil)),
		ByteSize:         total,
		OriginalFilename: sanitizeOriginalFilename(originalFilename),
	}, nil
}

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

func (s *Service) Store() *db.Store {
	return s.store
}

func (s *Service) IsAssetArchiveIntact(ctx context.Context, assetID string) (bool, error) {
	if strings.TrimSpace(assetID) == "" {
		return false, nil
	}
	var (
		storagePath      string
		expectedByteSize int64
	)
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT storage_path, byte_size
		FROM audio_assets
		WHERE id = ?
	`, assetID).Scan(&storagePath, &expectedByteSize)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup asset archive %q: %w", assetID, err)
	}
	diskPath, err := s.diskPathForStoragePath(storagePath)
	if err != nil {
		return false, nil
	}
	info, err := os.Stat(diskPath)
	if err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	if expectedByteSize > 0 && info.Size() != expectedByteSize {
		return false, nil
	}
	return true, nil
}

func (s *Service) IngestStaged(ctx context.Context, meta Meta, staged *StagedFile) (Result, error) {
	return s.IngestStagedWithOptions(ctx, meta, staged, IngestOptions{})
}

func (s *Service) IngestStagedWithOptions(ctx context.Context, meta Meta, staged *StagedFile, opts IngestOptions) (Result, error) {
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
		return Result{}, validationErrorf("sha256 mismatch: audio content does not match meta.sha256")
	}

	ext, codec, err := resolveSafeExtension(staged.OriginalFilename, meta.Codec)
	if err != nil {
		return Result{}, err
	}
	if meta.Codec == "" {
		meta.Codec = codec
	}

	startTime, err := parseStrictRFC3339(meta.StartedAt)
	if err != nil {
		return Result{}, validationErrorf("invalid started_at: %v", err)
	}
	startTime = startTime.UTC()

	if (meta.EndedAt == "" && (meta.DurationMs == nil || *meta.DurationMs == 0)) || meta.SampleRateHz == nil {
		if probe, probeErr := ProbeAudio(ctx, staged.TempPath); probeErr == nil {
			if meta.EndedAt == "" && (meta.DurationMs == nil || *meta.DurationMs == 0) && probe.DurationMs > 0 && probe.DurationMs <= maxDurationMs {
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
		parsed, err := parseStrictRFC3339(meta.EndedAt)
		if err != nil {
			return Result{}, validationErrorf("invalid ended_at: %v", err)
		}
		endTime = parsed.UTC()
	case meta.DurationMs != nil && *meta.DurationMs > 0:
		if *meta.DurationMs > maxDurationMs {
			return Result{}, validationErrorf("duration_ms exceeds maximum supported value %d", maxDurationMs)
		}
		endTime = startTime.Add(time.Duration(*meta.DurationMs) * time.Millisecond)
		if !endTime.After(startTime) || endTime.Year() > 9999 {
			return Result{}, validationErrorf("duration_ms overflows valid timestamp range")
		}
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

	trackPullSync := strings.TrimSpace(opts.PullSyncSource) != "" && strings.TrimSpace(opts.PullSyncExternalID) != ""
	pullSyncSource := strings.TrimSpace(opts.PullSyncSource)
	pullSyncExternalID := opts.PullSyncExternalID

	err = s.store.WriteTx(ctx, func(tx *sql.Tx) error {
		nowStr := s.now().UTC().Format(time.RFC3339)

		if trackPullSync {
			if existing, ok, err := s.lookupAndHealExistingPullSyncItem(ctx, tx, pullSyncSource, pullSyncExternalID, staged); err != nil {
				return err
			} else if ok {
				res = existing
				return nil
			}
		}

		if existing, ok, err := s.lookupAndHealExistingBySHA256(ctx, tx, meta.SHA256, staged); err != nil {
			return err
		} else if ok {
			if trackPullSync {
				if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, existing.AssetID, existing.SessionID, meta.SHA256, nowStr); err != nil {
					return err
				}
			}
			res = existing
			return nil
		}

		assetID := uuid.NewV7().String()
		isFinalInt := 0
		if meta.EffectiveIsFinalChunk() {
			isFinalInt = 1
		}

		var (
			matchedSessions []sessionRecord
			clientSessionID string
		)
		if opts.DisableTimeOverlapMerge {
			if meta.SessionClientID != "" {
				rec, ok, qErr := querySessionByClientID(ctx, tx, meta.SessionClientID)
				if qErr != nil {
					return qErr
				}
				if ok {
					matchedSessions = []sessionRecord{rec}
					clientSessionID = rec.ID
				}
			}
		} else {
			var matchErr error
			matchedSessions, clientSessionID, matchErr = findMatchingSessions(ctx, tx, meta.SessionClientID, startTime, endTime)
			if matchErr != nil {
				return matchErr
			}
		}

		if len(matchedSessions) == 0 {
			sessionID := uuid.NewV7().String()
			tagsJSON := marshalTags(meta.Tags)
			tsTrustedInt := 1
			if opts.DisableTimeOverlapMerge {
				tsTrustedInt = 0
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (
					id, session_client_id, title, source_type, source_app, device_name,
					started_at, ended_at, duration_ms, primary_asset_id, status,
					tags_json, timestamp_trusted, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?)
			`,
				sessionID, nullIfEmpty(meta.SessionClientID), meta.TitleHint,
				meta.SourceType, meta.SourceApp, meta.DeviceName,
				formatTime(startTime), formatTime(endTime), durationMs,
				assetID, tagsJSON, tsTrustedInt, nowStr, nowStr,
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

			if trackPullSync {
				if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, assetID, sessionID, meta.SHA256, nowStr); err != nil {
					return err
				}
			}

			if err := ctx.Err(); err != nil {
				return err
			}
			moved, err := placeArchiveFile(staged.TempPath, finalDiskPath, meta.SHA256, staged.ByteSize)
			if err != nil {
				return err
			}
			staged.consumed = true
			placedNew = moved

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

		target, others, err := selectTargetSession(ctx, tx, matchedSessions, clientSessionID, startTime, endTime)
		if err != nil {
			return err
		}

		for _, other := range others {
			if err := absorbSession(ctx, tx, &target, other); err != nil {
				return err
			}
		}

		role, needNewJob, demoteNonDual, hasDualPrimary, err := decideMergedRole(ctx, tx, &target, meta, startTime, endTime)
		if err != nil {
			return err
		}

		sessionHasDual := hasDualPrimary || (meta.ChannelLayout == layoutDualMeRemote && role == rolePrimary)
		if sessionHasDual {
			if err := demoteNonDualAndPruneJobs(ctx, tx, target.ID); err != nil {
				return err
			}
		}

		if err := insertAudioAsset(ctx, tx, assetInsert{
			id:               assetID,
			sessionID:        target.ID,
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

		mergedStart := target.StartTime
		if startTime.Before(mergedStart) {
			mergedStart = startTime
		}
		mergedEnd := target.EndTime
		if endTime.After(mergedEnd) {
			mergedEnd = endTime
		}
		mergedDuration := max(target.DurationMs, mergedEnd.Sub(mergedStart).Milliseconds())

		primaryAssetID := target.PrimaryAssetID
		sourceType := target.SourceType
		sourceApp := target.SourceApp
		deviceName := target.DeviceName
		title := target.Title
		status := target.Status
		sessionClientID := target.SessionClientID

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
			sessionClientID = cmp.Or(sessionClientID, meta.SessionClientID)
			if needNewJob && (status == "done" || status == "failed") {
				status = "queued"
			}
		}

		mergedTags := mergeTagsJSON(target.TagsJSON, meta.Tags)

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET session_client_id = ?, title = ?, source_type = ?, source_app = ?, device_name = ?,
			    started_at = ?, ended_at = ?, duration_ms = ?, primary_asset_id = ?,
			    status = ?, tags_json = ?, updated_at = ?
			WHERE id = ?
		`,
			nullIfEmpty(sessionClientID), title, sourceType, sourceApp, deviceName,
			formatTime(mergedStart), formatTime(mergedEnd), mergedDuration, primaryAssetID,
			status, mergedTags, nowStr, target.ID,
		); err != nil {
			return fmt.Errorf("update merged session: %w", err)
		}

		var jobID, jobStatus string
		if needNewJob {
			jobID, err = insertJob(ctx, tx, target.ID, assetID, nowStr)
			if err != nil {
				return err
			}
			jobStatus = "queued"
		} else {
			jobID, jobStatus, err = lookupSessionPrimaryJob(ctx, tx, target.ID, primaryAssetID)
			if err != nil {
				return err
			}
		}

		if trackPullSync {
			if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, assetID, target.ID, meta.SHA256, nowStr); err != nil {
				return err
			}
		}

		if err := ctx.Err(); err != nil {
			return err
		}
		moved, err := placeArchiveFile(staged.TempPath, finalDiskPath, meta.SHA256, staged.ByteSize)
		if err != nil {
			return err
		}
		staged.consumed = true
		placedNew = moved

		res = Result{
			JobID:        jobID,
			SessionID:    target.ID,
			AssetID:      assetID,
			Role:         role,
			Deduplicated: false,
			Status:       jobStatus,
		}
		return nil
	})

	if err != nil {
		if placedNew {
			s.cleanupOrphanArchive(storagePath, finalDiskPath)
		}
		if isUniqueSHA256Error(err) {
			if existing, ok, lookupErr := s.lookupExistingReadOnly(ctx, meta.SHA256); lookupErr == nil && ok {
				return existing, nil
			}
		}
		return Result{}, err
	}

	return res, nil
}

func (s *Service) cleanupOrphanArchive(storagePath, finalDiskPath string) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = s.store.WriteTx(cleanupCtx, func(tx *sql.Tx) error {
		var referenced bool
		if err := tx.QueryRowContext(cleanupCtx, `
			SELECT EXISTS(SELECT 1 FROM audio_assets WHERE storage_path = ?)
		`, storagePath).Scan(&referenced); err != nil {
			return err
		}
		if !referenced {
			_ = os.Remove(finalDiskPath)
		}
		return nil
	})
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

func findMatchingSessions(ctx context.Context, tx *sql.Tx, clientID string, start, end time.Time) ([]sessionRecord, string, error) {
	matched := make(map[string]sessionRecord)
	searchStart, searchEnd := start, end
	var clientSessionID string

	if clientID != "" {
		rec, ok, err := querySessionByClientID(ctx, tx, clientID)
		if err != nil {
			return nil, "", err
		}
		if ok {
			matched[rec.ID] = rec
			clientSessionID = rec.ID
			if rec.StartTime.Before(searchStart) {
				searchStart = rec.StartTime
			}
			if rec.EndTime.After(searchEnd) {
				searchEnd = rec.EndTime
			}
		}
	}

	for {
		expanded := false
		minEnded := formatTime(searchStart.Add(-2 * time.Minute))
		maxStarted := formatTime(searchEnd.Add(2 * time.Minute))

		rows, err := tx.QueryContext(ctx, `
			SELECT id, COALESCE(session_client_id, ''), title, source_type, source_app, device_name,
			       started_at, ended_at, duration_ms, COALESCE(primary_asset_id, ''), status, tags_json
			FROM sessions
			WHERE timestamp_trusted = 1
			  AND started_at <= ? AND ended_at >= ?
			ORDER BY started_at ASC, id ASC
		`, maxStarted, minEnded)
		if err != nil {
			return nil, "", fmt.Errorf("query candidate sessions: %w", err)
		}

		for rows.Next() {
			rec, ok, err := scanSessionRow(rows)
			if err != nil {
				_ = rows.Close()
				return nil, "", err
			}
			if !ok {
				continue
			}
			if _, exists := matched[rec.ID]; exists {
				continue
			}
			if _, overlaps := intervalsOverlap(searchStart, searchEnd, rec.StartTime, rec.EndTime); !overlaps {
				continue
			}
			matched[rec.ID] = rec
			if rec.StartTime.Before(searchStart) {
				searchStart = rec.StartTime
				expanded = true
			}
			if rec.EndTime.After(searchEnd) {
				searchEnd = rec.EndTime
				expanded = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, "", fmt.Errorf("iterate candidate sessions: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, "", fmt.Errorf("close candidate sessions: %w", err)
		}
		if !expanded {
			break
		}
	}

	result := make([]sessionRecord, 0, len(matched))
	for _, rec := range matched {
		result = append(result, rec)
	}
	slices.SortFunc(result, func(a, b sessionRecord) int {
		if c := a.StartTime.Compare(b.StartTime); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return result, clientSessionID, nil
}

func scanSessionRow(scanner interface{ Scan(...any) error }) (sessionRecord, bool, error) {
	var (
		rec            sessionRecord
		started, ended string
	)
	if err := scanner.Scan(
		&rec.ID, &rec.SessionClientID, &rec.Title, &rec.SourceType, &rec.SourceApp, &rec.DeviceName,
		&started, &ended, &rec.DurationMs, &rec.PrimaryAssetID, &rec.Status, &rec.TagsJSON,
	); err != nil {
		return sessionRecord{}, false, fmt.Errorf("scan candidate session: %w", err)
	}
	st, err := time.Parse(time.RFC3339Nano, started)
	if err != nil {
		return sessionRecord{}, false, nil
	}
	et, err := time.Parse(time.RFC3339Nano, ended)
	if err != nil {
		et = st.Add(time.Duration(rec.DurationMs) * time.Millisecond)
	}
	rec.StartTime = st.UTC()
	rec.EndTime = et.UTC()
	return rec, true, nil
}

func querySessionByClientID(ctx context.Context, tx *sql.Tx, clientID string) (sessionRecord, bool, error) {
	var (
		rec            sessionRecord
		started, ended string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT s.id, COALESCE(s.session_client_id, ''), s.title, s.source_type, s.source_app, s.device_name,
		       s.started_at, s.ended_at, s.duration_ms, COALESCE(s.primary_asset_id, ''), s.status, s.tags_json
		FROM sessions s
		WHERE s.session_client_id = ?
		   OR EXISTS (
		       SELECT 1 FROM audio_assets a
		       WHERE a.session_id = s.id AND a.session_client_id = ?
		   )
		ORDER BY CASE WHEN s.session_client_id = ? THEN 0 ELSE 1 END, s.started_at ASC, s.id ASC
		LIMIT 1
	`, clientID, clientID, clientID).Scan(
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

func selectTargetSession(ctx context.Context, tx *sql.Tx, sessions []sessionRecord, clientSessionID string, start, end time.Time) (sessionRecord, []sessionRecord, error) {
	if len(sessions) == 1 {
		return sessions[0], nil, nil
	}

	hasDual := make(map[string]bool, len(sessions))
	for _, rec := range sessions {
		var exists bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM audio_assets
				WHERE session_id = ? AND role = 'primary' AND channel_layout = ?
			)
		`, rec.ID, layoutDualMeRemote).Scan(&exists); err != nil {
			return sessionRecord{}, nil, fmt.Errorf("check session dual primary: %w", err)
		}
		hasDual[rec.ID] = exists
	}

	bestIdx := 0
	for i := 1; i < len(sessions); i++ {
		if sessionPriorityLess(sessions[i], sessions[bestIdx], hasDual, clientSessionID, start, end) {
			bestIdx = i
		}
	}

	target := sessions[bestIdx]
	others := make([]sessionRecord, 0, len(sessions)-1)
	for i, rec := range sessions {
		if i != bestIdx {
			others = append(others, rec)
		}
	}
	return target, others, nil
}

func sessionPriorityLess(a, b sessionRecord, hasDual map[string]bool, clientSessionID string, start, end time.Time) bool {
	if hasDual[a.ID] != hasDual[b.ID] {
		return hasDual[a.ID]
	}
	aClient := a.ID == clientSessionID
	bClient := b.ID == clientSessionID
	if aClient != bClient {
		return aClient
	}
	aOverlap, _ := intervalsOverlap(start, end, a.StartTime, a.EndTime)
	bOverlap, _ := intervalsOverlap(start, end, b.StartTime, b.EndTime)
	if aOverlap != bOverlap {
		return aOverlap > bOverlap
	}
	if c := a.StartTime.Compare(b.StartTime); c != 0 {
		return c < 0
	}
	return a.ID < b.ID
}

func absorbSession(ctx context.Context, tx *sql.Tx, target *sessionRecord, other sessionRecord) error {
	for _, stmt := range []string{
		`UPDATE audio_assets SET session_id = ? WHERE session_id = ?`,
		`UPDATE jobs SET session_id = ? WHERE session_id = ?`,
		`UPDATE transcript_segments SET session_id = ? WHERE session_id = ?`,
		`UPDATE semantic_chunks SET session_id = ? WHERE session_id = ?`,
		`UPDATE edit_drafts SET session_id = ? WHERE session_id = ?`,
		`UPDATE pull_sync_items SET session_id = ? WHERE session_id = ?`,
		`UPDATE OR IGNORE session_speakers SET session_id = ? WHERE session_id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, target.ID, other.ID); err != nil {
			return fmt.Errorf("re-parent absorbed session %s: %w", other.ID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_speakers WHERE session_id = ?`, other.ID); err != nil {
		return fmt.Errorf("cleanup absorbed session speakers %s: %w", other.ID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, other.ID); err != nil {
		return fmt.Errorf("delete absorbed session %s: %w", other.ID, err)
	}

	if other.StartTime.Before(target.StartTime) {
		target.StartTime = other.StartTime
	}
	if other.EndTime.After(target.EndTime) {
		target.EndTime = other.EndTime
	}
	target.DurationMs = max(target.DurationMs, other.DurationMs, target.EndTime.Sub(target.StartTime).Milliseconds())
	target.Title = cmp.Or(target.Title, other.Title)
	target.SourceApp = cmp.Or(target.SourceApp, other.SourceApp)
	target.DeviceName = cmp.Or(target.DeviceName, other.DeviceName)
	target.SessionClientID = cmp.Or(target.SessionClientID, other.SessionClientID)

	var otherTags []string
	_ = json.Unmarshal([]byte(other.TagsJSON), &otherTags)
	target.TagsJSON = mergeTagsJSON(target.TagsJSON, otherTags)
	return nil
}

func demoteNonDualAndPruneJobs(ctx context.Context, tx *sql.Tx, sessionID string) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE audio_assets
		SET role = 'backup'
		WHERE session_id = ? AND role = 'primary' AND channel_layout != ?
	`, sessionID, layoutDualMeRemote); err != nil {
		return fmt.Errorf("demote prior primary assets: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM jobs
		WHERE session_id = ?
		  AND status = 'queued'
		  AND asset_id IN (
		      SELECT id FROM audio_assets
		      WHERE session_id = ? AND role = 'backup'
		  )
	`, sessionID, sessionID); err != nil {
		return fmt.Errorf("delete queued jobs for demoted backup assets: %w", err)
	}
	return nil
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

func decideMergedRole(ctx context.Context, tx *sql.Tx, session *sessionRecord, meta Meta, startTime, endTime time.Time) (role string, needNewJob bool, demoteNonDual bool, hasDualPrimary bool, err error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(session_client_id, ''), role, channel_layout, started_at, ended_at
		FROM audio_assets
		WHERE session_id = ?
	`, session.ID)
	if err != nil {
		return "", false, false, false, fmt.Errorf("query session assets: %w", err)
	}
	defer rows.Close()

	var (
		hasNonDualPrimary   bool
		sameClientSession   = meta.SessionClientID != "" && meta.SessionClientID == session.SessionClientID
		overlapsDualPrimary bool
	)
	for rows.Next() {
		var clientID, assetRole, layout, started, ended string
		if err := rows.Scan(&clientID, &assetRole, &layout, &started, &ended); err != nil {
			return "", false, false, false, fmt.Errorf("scan session asset: %w", err)
		}
		if meta.SessionClientID != "" && clientID == meta.SessionClientID {
			sameClientSession = true
		}
		if assetRole != rolePrimary {
			continue
		}
		if layout == layoutDualMeRemote {
			hasDualPrimary = true
			st, err1 := time.Parse(time.RFC3339Nano, started)
			et, err2 := time.Parse(time.RFC3339Nano, ended)
			if err1 == nil && err2 == nil {
				if _, overlaps := intervalsOverlap(startTime, endTime, st.UTC(), et.UTC()); overlaps {
					overlapsDualPrimary = true
				}
			}
		} else {
			hasNonDualPrimary = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, false, false, fmt.Errorf("iterate session assets: %w", err)
	}

	incomingDual := meta.ChannelLayout == layoutDualMeRemote

	if sameClientSession {
		if incomingDual {
			return rolePrimary, true, hasNonDualPrimary, hasDualPrimary, nil
		}
		if !hasDualPrimary {
			return rolePrimary, true, false, hasDualPrimary, nil
		}
		return roleBackup, false, false, hasDualPrimary, nil
	}

	if incomingDual {
		if !overlapsDualPrimary {
			return rolePrimary, true, hasNonDualPrimary, hasDualPrimary, nil
		}
		return roleBackup, false, false, hasDualPrimary, nil
	}

	return roleBackup, false, false, hasDualPrimary, nil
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
			original_filename, meta_json, external_source, external_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		a.id, a.sessionID, nullIfEmpty(a.meta.SessionClientID), a.meta.EffectiveChunkIndex(), a.isFinalChunk, a.role,
		a.meta.SourceType, a.meta.SourceApp, a.meta.DeviceName, a.meta.ChannelLayout, a.meta.EffectiveSampleRateHz(), a.meta.Codec,
		formatTime(a.startTime), formatTime(a.endTime), a.durationMs, a.meta.SHA256, a.byteSize, a.storagePath,
		a.originalFilename, a.metaJSON, a.meta.ExternalSource, a.meta.ExternalID, a.createdAt,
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

func upsertPullSyncItemTx(ctx context.Context, tx *sql.Tx, sourceName, externalID, assetID, sessionID, hash, createdAt string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, sha256, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_name, external_id) DO UPDATE SET
			asset_id = excluded.asset_id,
			session_id = excluded.session_id,
			sha256 = excluded.sha256
		WHERE pull_sync_items.status != ?
		  AND (
			pull_sync_items.asset_id = ''
			OR NOT EXISTS (SELECT 1 FROM audio_assets WHERE id = pull_sync_items.asset_id)
		  )
	`, sourceName, externalID, assetID, sessionID, hash, db.PullSyncItemStatusSynced, createdAt, db.PullSyncItemStatusDeleted)
	if err != nil {
		return fmt.Errorf("upsert pull_sync_items for %q: %w", sourceName, err)
	}
	return nil
}

func (s *Service) lookupAndHealExistingPullSyncItem(ctx context.Context, tx *sql.Tx, sourceName, externalID string, staged *StagedFile) (Result, bool, error) {
	var itemStatus string
	if err := tx.QueryRowContext(ctx, `
		SELECT status FROM pull_sync_items
		WHERE source_name = ? AND external_id = ?
	`, sourceName, externalID).Scan(&itemStatus); err == nil {
		if itemStatus == db.PullSyncItemStatusDeleted {
			return Result{
				Deduplicated: true,
				Status:       db.PullSyncItemStatusDeleted,
			}, true, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, fmt.Errorf("check pull sync item status for %q: %w", sourceName, err)
	}

	var (
		assetID, sessionID, role string
		primaryAssetID           string
		storagePath              string
		expectedSHA256           string
		expectedByteSize         int64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT a.id, a.session_id, a.role, COALESCE(s.primary_asset_id, ''), a.storage_path, a.sha256, a.byte_size
		FROM pull_sync_items p
		JOIN audio_assets a ON a.id = p.asset_id
		JOIN sessions s ON s.id = a.session_id
		WHERE p.source_name = ? AND p.external_id = ?
	`, sourceName, externalID).Scan(&assetID, &sessionID, &role, &primaryAssetID, &storagePath, &expectedSHA256, &expectedByteSize)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, fmt.Errorf("lookup existing pull sync item for %q: %w", sourceName, err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE pull_sync_items
		SET session_id = ?
		WHERE source_name = ? AND external_id = ? AND session_id != ?
	`, sessionID, sourceName, externalID, sessionID); err != nil {
		return Result{}, false, fmt.Errorf("sync pull_sync_items session_id: %w", err)
	}

	diskPath, err := s.diskPathForStoragePath(storagePath)
	if err != nil {
		return Result{}, false, err
	}
	if !isArchiveFileIntact(diskPath, expectedSHA256, expectedByteSize) {
		if staged != nil && staged.TempPath != "" && !staged.consumed && staged.SHA256 == expectedSHA256 {
			if err := os.MkdirAll(filepath.Dir(diskPath), 0o755); err != nil {
				return Result{}, false, fmt.Errorf("create archive partition dir for heal: %w", err)
			}
			if err := os.Rename(staged.TempPath, diskPath); err != nil {
				return Result{}, false, fmt.Errorf("heal missing pullsync archive file: %w", err)
			}
			staged.consumed = true
		} else {
			return Result{}, false, fmt.Errorf("archived audio missing or corrupt at %s", storagePath)
		}
	}

	jobID, status, err := lookupJobForAsset(ctx, tx, sessionID, assetID, role, primaryAssetID)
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

func (s *Service) lookupAndHealExistingBySHA256(ctx context.Context, tx *sql.Tx, hash string, staged *StagedFile) (Result, bool, error) {
	var (
		assetID, sessionID, role string
		primaryAssetID           string
		storagePath              string
		expectedByteSize         int64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT a.id, a.session_id, a.role, COALESCE(s.primary_asset_id, ''), a.storage_path, a.byte_size
		FROM audio_assets a
		JOIN sessions s ON s.id = a.session_id
		WHERE a.sha256 = ?
	`, hash).Scan(&assetID, &sessionID, &role, &primaryAssetID, &storagePath, &expectedByteSize)
	if errors.Is(err, sql.ErrNoRows) {
		return Result{}, false, nil
	}
	if err != nil {
		return Result{}, false, fmt.Errorf("lookup existing asset by sha256: %w", err)
	}

	diskPath, err := s.diskPathForStoragePath(storagePath)
	if err != nil {
		return Result{}, false, err
	}
	if !isArchiveFileIntact(diskPath, hash, expectedByteSize) {
		if staged == nil || staged.TempPath == "" || staged.consumed {
			return Result{}, false, fmt.Errorf("archived audio missing or corrupt at %s", storagePath)
		}
		if err := os.MkdirAll(filepath.Dir(diskPath), 0o755); err != nil {
			return Result{}, false, fmt.Errorf("create archive partition dir for heal: %w", err)
		}
		if err := os.Rename(staged.TempPath, diskPath); err != nil {
			return Result{}, false, fmt.Errorf("heal missing archive file: %w", err)
		}
		staged.consumed = true
	}

	jobID, status, err := lookupJobForAsset(ctx, tx, sessionID, assetID, role, primaryAssetID)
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

	preferredAssetID := assetID
	if role == roleBackup && primaryAssetID != "" {
		preferredAssetID = primaryAssetID
	}

	var jobID, status string
	err = s.store.Reader().QueryRowContext(ctx, `
		SELECT id, status FROM jobs
		WHERE asset_id = ? OR asset_id = ?
		ORDER BY CASE WHEN asset_id = ? THEN 0 ELSE 1 END, created_at DESC
		LIMIT 1
	`, preferredAssetID, primaryAssetID, preferredAssetID).Scan(&jobID, &status)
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

func lookupJobForAsset(ctx context.Context, tx *sql.Tx, sessionID, assetID, role, primaryAssetID string) (string, string, error) {
	if role == roleBackup && primaryAssetID != "" {
		return lookupSessionPrimaryJob(ctx, tx, sessionID, primaryAssetID)
	}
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

func (s *Service) diskPathForStoragePath(storagePath string) (string, error) {
	rel, ok := strings.CutPrefix(storagePath, "archive/")
	if !ok {
		rel = storagePath
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid archive storage path %q", storagePath)
	}
	return filepath.Join(s.archiveDir, clean), nil
}

func isArchiveFileIntact(diskPath, expectedSHA256 string, expectedSize int64) bool {
	info, err := os.Stat(diskPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if expectedSize > 0 && info.Size() != expectedSize {
		return false
	}
	gotHash, err := hashFileSHA256(diskPath)
	if err != nil {
		return false
	}
	return gotHash == expectedSHA256
}

func placeArchiveFile(src, dst, expectedSHA256 string, expectedSize int64) (bool, error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, fmt.Errorf("create archive partition dir: %w", err)
	}
	if _, err := os.Stat(dst); err == nil {
		if isArchiveFileIntact(dst, expectedSHA256, expectedSize) {
			_ = os.Remove(src)
			return false, nil
		}
		if err := os.Rename(src, dst); err != nil {
			return false, fmt.Errorf("replace corrupt orphan archive: %w", err)
		}
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat archive destination: %w", err)
	}

	if err := os.Rename(src, dst); err != nil {
		return false, fmt.Errorf("move audio to archive: %w", err)
	}
	return true, nil
}

func resolveSafeExtension(originalFilename, codec string) (string, string, error) {
	if codec != "" {
		mappedExt, ok := codecToExtension[codec]
		if !ok {
			return "", "", validationErrorf("unsupported codec %q", codec)
		}
		return mappedExt, codec, nil
	}
	ext := strings.ToLower(filepath.Ext(filepath.Base(originalFilename)))
	if inferredCodec, ok := allowedExtensions[ext]; ok {
		return ext, inferredCodec, nil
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

func normalizeTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, tag := range tags {
		trimmed := strings.TrimSpace(tag)
		if trimmed != "" && !slices.Contains(out, trimmed) {
			out = append(out, trimmed)
		}
	}
	return out
}

func marshalTags(tags []string) string {
	normalized := normalizeTags(tags)
	if len(normalized) == 0 {
		return "[]"
	}
	b, err := json.Marshal(normalized)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func mergeTagsJSON(existingJSON string, incoming []string) string {
	var existing []string
	if strings.TrimSpace(existingJSON) != "" {
		_ = json.Unmarshal([]byte(existingJSON), &existing)
	}
	combined := make([]string, 0, len(existing)+len(incoming))
	combined = append(combined, existing...)
	combined = append(combined, incoming...)
	return marshalTags(combined)
}

func isUniqueSHA256Error(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") && strings.Contains(msg, "audio_assets.sha256")
}
