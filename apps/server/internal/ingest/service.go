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
	rolePrimary             = "primary"
	roleBackup              = "backup"
	roleRaw                 = "raw"
	layoutDualMeRemote      = "dual_me_remote"
	staleTempFileAge        = time.Hour
	defaultContinuousMinDur = 20 * time.Minute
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
	JobID          string `json:"job_id"`
	SessionID      string `json:"session_id"`
	AssetID        string `json:"asset_id"`
	RawRecordingID string `json:"raw_recording_id,omitempty"`
	Role           string `json:"role"`
	Deduplicated   bool   `json:"deduplicated"`
	Status         string `json:"status"`
}

type ContinuousAudioConfig struct {
	Enabled           bool
	MinDuration       time.Duration
	MinSpeechDuration time.Duration
}

type ServiceOption func(*Service)

func WithContinuousAudio(cfg ContinuousAudioConfig) ServiceOption {
	return func(s *Service) {
		s.continuous = cfg
	}
}

type IngestOptions struct {
	TimestampUntrusted bool
	PullSyncSource     string
	PullSyncExternalID string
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
	continuous ContinuousAudioConfig
}

func NewService(store *db.Store, archiveDir string, logger *slog.Logger, opts ...ServiceOption) (*Service, error) {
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
	svc := &Service{
		store:      store,
		archiveDir: absArchive,
		tmpDir:     tmpDir,
		logger:     logger,
		now:        func() time.Time { return time.Now().UTC() },
		continuous: ContinuousAudioConfig{
			Enabled:     true,
			MinDuration: defaultContinuousMinDur,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc, nil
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
	return s.checkArchiveFileSize(storagePath, expectedByteSize), nil
}

func (s *Service) IsRawRecordingArchiveIntact(ctx context.Context, rawRecordingID string) (bool, error) {
	if strings.TrimSpace(rawRecordingID) == "" {
		return false, nil
	}
	var (
		storagePath      string
		expectedByteSize int64
	)
	err := s.store.Reader().QueryRowContext(ctx, `
		SELECT storage_path, byte_size
		FROM raw_recordings
		WHERE id = ?
	`, rawRecordingID).Scan(&storagePath, &expectedByteSize)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup raw recording archive %q: %w", rawRecordingID, err)
	}
	return s.checkArchiveFileSize(storagePath, expectedByteSize), nil
}

func (s *Service) IsPullSyncItemArchiveIntact(ctx context.Context, item db.PullSyncItem) (bool, error) {
	if strings.TrimSpace(item.RawRecordingID) != "" {
		return s.IsRawRecordingArchiveIntact(ctx, item.RawRecordingID)
	}
	if strings.TrimSpace(item.AssetID) != "" {
		return s.IsAssetArchiveIntact(ctx, item.AssetID)
	}
	return false, nil
}

func (s *Service) checkArchiveFileSize(storagePath string, expectedByteSize int64) bool {
	diskPath, err := s.diskPathForStoragePath(storagePath)
	if err != nil {
		return false
	}
	info, err := os.Stat(diskPath)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if expectedByteSize > 0 && info.Size() != expectedByteSize {
		return false
	}
	return true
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
				if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, existing.AssetID, existing.SessionID, existing.RawRecordingID, meta.SHA256, nowStr); err != nil {
					return err
				}
			}
			res = existing
			return nil
		}

		if s.shouldRouteContinuousRaw(meta, durationMs) {
			rawID := uuid.NewV7().String()
			tagsJSON := marshalTags(meta.Tags)
			tsTrustedInt := 1
			if opts.TimestampUntrusted {
				tsTrustedInt = 0
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO raw_recordings (
					id, sha256, storage_path, byte_size, original_filename,
					source_type, source_app, device_name, channel_layout, sample_rate_hz, codec,
					started_at, ended_at, duration_ms, title_hint, tags_json, meta_json,
					external_source, external_id, timestamp_trusted, status, episode_count,
					created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', 0, ?, ?)
			`,
				rawID, meta.SHA256, storagePath, staged.ByteSize, staged.OriginalFilename,
				meta.SourceType, meta.SourceApp, meta.DeviceName, meta.ChannelLayout, meta.EffectiveSampleRateHz(), meta.Codec,
				formatTime(startTime), formatTime(endTime), durationMs, meta.TitleHint, tagsJSON, string(metaBytes),
				meta.ExternalSource, meta.ExternalID, tsTrustedInt, nowStr, nowStr,
			); err != nil {
				return fmt.Errorf("insert raw recording: %w", err)
			}

			jobID, err := insertSliceJob(ctx, tx, rawID, nowStr)
			if err != nil {
				return err
			}

			if trackPullSync {
				if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, "", "", rawID, meta.SHA256, nowStr); err != nil {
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
				JobID:          jobID,
				RawRecordingID: rawID,
				AssetID:        "",
				Role:           roleRaw,
				Deduplicated:   false,
				Status:         "queued",
			}
			return nil
		}

		assetID := uuid.NewV7().String()
		isFinalInt := 0
		if meta.EffectiveIsFinalChunk() {
			isFinalInt = 1
		}

		var (
			target   sessionRecord
			hasMatch bool
		)
		if meta.SessionClientID != "" {
			rec, ok, qErr := querySessionByClientID(ctx, tx, meta.SessionClientID)
			if qErr != nil {
				return qErr
			}
			if ok {
				target = rec
				hasMatch = true
			}
		}

		if !hasMatch {
			sessionID := uuid.NewV7().String()
			tagsJSON := marshalTags(meta.Tags)
			tsTrustedInt := 1
			if opts.TimestampUntrusted {
				tsTrustedInt = 0
			}
			kind := initialSessionKind(meta)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (
					id, session_client_id, title, kind, source_type, source_app, device_name,
					started_at, ended_at, duration_ms, primary_asset_id, status,
					tags_json, timestamp_trusted, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?)
			`,
				sessionID, nullIfEmpty(meta.SessionClientID), meta.TitleHint, kind,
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
				if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, assetID, sessionID, "", meta.SHA256, nowStr); err != nil {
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

		if err := insertAudioAsset(ctx, tx, assetInsert{
			id:               assetID,
			sessionID:        target.ID,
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

		mergedStart := target.StartTime
		mergedEnd := target.EndTime
		if startTime.Before(mergedStart) {
			mergedStart = startTime
		}
		if endTime.After(mergedEnd) {
			mergedEnd = endTime
		}
		mergedDuration := max(target.DurationMs, mergedEnd.Sub(mergedStart).Milliseconds())

		title := target.Title
		if title == "" && meta.TitleHint != "" {
			title = meta.TitleHint
		}
		sourceApp := cmp.Or(target.SourceApp, meta.SourceApp)
		deviceName := cmp.Or(target.DeviceName, meta.DeviceName)
		sessionClientID := cmp.Or(target.SessionClientID, meta.SessionClientID)
		status := target.Status
		if status == "done" || status == "failed" {
			status = "queued"
		}
		mergedTags := mergeTagsJSON(target.TagsJSON, meta.Tags)

		kind := target.Kind
		if meta.ChannelLayout == layoutDualMeRemote {
			kind = db.SessionKindMeeting
		}
		if !db.IsValidSessionKind(kind) {
			kind = db.SessionKindMeeting
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET session_client_id = ?, title = ?, kind = ?, source_type = ?, source_app = ?, device_name = ?,
			    started_at = ?, ended_at = ?, duration_ms = ?, primary_asset_id = ?,
			    status = ?, duplicate_of_session_id = '', tags_json = ?, updated_at = ?
			WHERE id = ?
		`,
			nullIfEmpty(sessionClientID), title, kind, target.SourceType, sourceApp, deviceName,
			formatTime(mergedStart), formatTime(mergedEnd), mergedDuration, target.PrimaryAssetID,
			status, mergedTags, nowStr, target.ID,
		); err != nil {
			return fmt.Errorf("update merged session: %w", err)
		}
		if target.Status == "done" && status != "done" {
			if err := db.ReconcileSessionDuplicatesTx(ctx, tx, target.ID, nowStr); err != nil {
				return fmt.Errorf("reconcile duplicates after reopening session %s: %w", target.ID, err)
			}
		}

		jobID, err := insertJob(ctx, tx, target.ID, assetID, nowStr)
		if err != nil {
			return err
		}

		if trackPullSync {
			if err := upsertPullSyncItemTx(ctx, tx, pullSyncSource, pullSyncExternalID, assetID, target.ID, "", meta.SHA256, nowStr); err != nil {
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
			Role:         rolePrimary,
			Deduplicated: false,
			Status:       "queued",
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
			    OR EXISTS(SELECT 1 FROM raw_recordings WHERE storage_path = ?)
		`, storagePath, storagePath).Scan(&referenced); err != nil {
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
	ID                string
	SessionClientID   string
	Title             string
	Kind              string
	SourceRecordingID string
	SourceType        string
	SourceApp         string
	DeviceName        string
	StartTime         time.Time
	EndTime           time.Time
	DurationMs        int64
	PrimaryAssetID    string
	Status            string
	TagsJSON          string
}

func (s *Service) shouldRouteContinuousRaw(meta Meta, durationMs int64) bool {
	if !s.continuous.Enabled || s.continuous.MinDuration <= 0 {
		return false
	}
	switch meta.SourceType {
	case "offline_bean", "phone_memo", "manual_import":
	default:
		return false
	}
	if meta.ChannelLayout == layoutDualMeRemote || meta.SessionClientID != "" {
		return false
	}
	return durationMs >= s.continuous.MinDuration.Milliseconds()
}

func initialSessionKind(meta Meta) string {
	if meta.ChannelLayout == layoutDualMeRemote || db.IsMeetingSourceApp(meta.SourceApp) {
		return db.SessionKindMeeting
	}
	if meta.SourceType == "phone_memo" {
		return db.SessionKindVoiceNote
	}
	return db.SessionKindConversation
}

func querySessionByClientID(ctx context.Context, tx *sql.Tx, clientID string) (sessionRecord, bool, error) {
	var (
		rec            sessionRecord
		started, ended string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT s.id, COALESCE(s.session_client_id, ''), s.title, s.kind, s.source_recording_id, s.source_type, s.source_app, s.device_name,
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
		&rec.ID, &rec.SessionClientID, &rec.Title, &rec.Kind, &rec.SourceRecordingID, &rec.SourceType, &rec.SourceApp, &rec.DeviceName,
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
			id, session_id, asset_id, raw_recording_id, job_type, status, stage,
			attempts, max_attempts, created_at, updated_at
		) VALUES (?, ?, ?, NULL, 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, jobID, sessionID, assetID, nowStr, nowStr); err != nil {
		return "", fmt.Errorf("insert job: %w", err)
	}
	return jobID, nil
}

func insertSliceJob(ctx context.Context, tx *sql.Tx, rawRecordingID, nowStr string) (string, error) {
	jobID := uuid.NewV7().String()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO jobs (
			id, session_id, asset_id, raw_recording_id, job_type, status, stage,
			attempts, max_attempts, created_at, updated_at
		) VALUES (?, NULL, NULL, ?, 'slice', 'queued', 'ingested', 0, 3, ?, ?)
	`, jobID, rawRecordingID, nowStr, nowStr); err != nil {
		return "", fmt.Errorf("insert slice job: %w", err)
	}
	return jobID, nil
}

func upsertPullSyncItemTx(ctx context.Context, tx *sql.Tx, sourceName, externalID, assetID, sessionID, rawRecordingID, hash, createdAt string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO pull_sync_items (source_name, external_id, asset_id, session_id, raw_recording_id, sha256, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(source_name, external_id) DO UPDATE SET
			asset_id = excluded.asset_id,
			session_id = excluded.session_id,
			raw_recording_id = excluded.raw_recording_id,
			sha256 = excluded.sha256
		WHERE pull_sync_items.status != ?
		  AND (
			(pull_sync_items.asset_id = '' AND pull_sync_items.raw_recording_id = '')
			OR (
				(pull_sync_items.asset_id = '' OR NOT EXISTS (SELECT 1 FROM audio_assets WHERE id = pull_sync_items.asset_id))
				AND (pull_sync_items.raw_recording_id = '' OR NOT EXISTS (SELECT 1 FROM raw_recordings WHERE id = pull_sync_items.raw_recording_id))
			)
		  )
	`, sourceName, externalID, assetID, sessionID, rawRecordingID, hash, db.PullSyncItemStatusSynced, createdAt, db.PullSyncItemStatusDeleted)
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
		var (
			rawID       string
			rawPath     string
			rawSHA      string
			rawByteSize int64
			rawStatus   string
		)
		rawErr := tx.QueryRowContext(ctx, `
			SELECT r.id, r.storage_path, r.sha256, r.byte_size, r.status
			FROM pull_sync_items p
			JOIN raw_recordings r ON r.id = p.raw_recording_id
			WHERE p.source_name = ? AND p.external_id = ?
		`, sourceName, externalID).Scan(&rawID, &rawPath, &rawSHA, &rawByteSize, &rawStatus)
		if errors.Is(rawErr, sql.ErrNoRows) {
			return Result{}, false, nil
		}
		if rawErr != nil {
			return Result{}, false, fmt.Errorf("lookup existing pull sync raw recording for %q: %w", sourceName, rawErr)
		}
		if err := s.healArchiveFileIfNeeded(rawPath, rawSHA, rawByteSize, staged); err != nil {
			return Result{}, false, err
		}
		jobID, jobStatus, err := lookupSliceJobForRaw(ctx, tx, rawID, rawStatus)
		if err != nil {
			return Result{}, false, err
		}
		return Result{
			JobID:          jobID,
			RawRecordingID: rawID,
			AssetID:        "",
			Role:           roleRaw,
			Deduplicated:   true,
			Status:         jobStatus,
		}, true, nil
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

func (s *Service) healArchiveFileIfNeeded(storagePath, expectedSHA256 string, expectedByteSize int64, staged *StagedFile) error {
	diskPath, err := s.diskPathForStoragePath(storagePath)
	if err != nil {
		return err
	}
	if isArchiveFileIntact(diskPath, expectedSHA256, expectedByteSize) {
		return nil
	}
	if staged == nil || staged.TempPath == "" || staged.consumed || staged.SHA256 != expectedSHA256 {
		return fmt.Errorf("archived audio missing or corrupt at %s", storagePath)
	}
	if err := os.MkdirAll(filepath.Dir(diskPath), 0o755); err != nil {
		return fmt.Errorf("create archive partition dir for heal: %w", err)
	}
	if err := os.Rename(staged.TempPath, diskPath); err != nil {
		return fmt.Errorf("heal missing archive file: %w", err)
	}
	staged.consumed = true
	return nil
}

func lookupSliceJobForRaw(ctx context.Context, tx *sql.Tx, rawID, fallbackStatus string) (string, string, error) {
	var jobID, status string
	err := tx.QueryRowContext(ctx, `
		SELECT id, status FROM jobs
		WHERE raw_recording_id = ? AND job_type = 'slice'
		ORDER BY created_at DESC
		LIMIT 1
	`, rawID).Scan(&jobID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", cmp.Or(fallbackStatus, "queued"), nil
	}
	if err != nil {
		return "", "", fmt.Errorf("lookup slice job for raw recording %s: %w", rawID, err)
	}
	return jobID, status, nil
}

func (s *Service) lookupAndHealExistingBySHA256(ctx context.Context, tx *sql.Tx, hash string, staged *StagedFile) (Result, bool, error) {
	var (
		rawID       string
		rawPath     string
		rawByteSize int64
		rawStatus   string
	)
	rawErr := tx.QueryRowContext(ctx, `
		SELECT id, storage_path, byte_size, status
		FROM raw_recordings
		WHERE sha256 = ?
	`, hash).Scan(&rawID, &rawPath, &rawByteSize, &rawStatus)
	if rawErr == nil {
		if err := s.healArchiveFileIfNeeded(rawPath, hash, rawByteSize, staged); err != nil {
			return Result{}, false, err
		}
		jobID, status, err := lookupSliceJobForRaw(ctx, tx, rawID, rawStatus)
		if err != nil {
			return Result{}, false, err
		}
		return Result{
			JobID:          jobID,
			RawRecordingID: rawID,
			AssetID:        "",
			Role:           roleRaw,
			Deduplicated:   true,
			Status:         status,
		}, true, nil
	}
	if !errors.Is(rawErr, sql.ErrNoRows) {
		return Result{}, false, fmt.Errorf("lookup existing raw recording by sha256: %w", rawErr)
	}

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

	if err := s.healArchiveFileIfNeeded(storagePath, hash, expectedByteSize, staged); err != nil {
		return Result{}, false, err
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
	var rawID, rawStatus string
	rawErr := s.store.Reader().QueryRowContext(ctx, `
		SELECT id, status FROM raw_recordings WHERE sha256 = ?
	`, hash).Scan(&rawID, &rawStatus)
	if rawErr == nil {
		var jobID, status string
		err := s.store.Reader().QueryRowContext(ctx, `
			SELECT id, status FROM jobs WHERE raw_recording_id = ? AND job_type = 'slice' ORDER BY created_at DESC LIMIT 1
		`, rawID).Scan(&jobID, &status)
		if errors.Is(err, sql.ErrNoRows) {
			status = cmp.Or(rawStatus, "queued")
		} else if err != nil {
			return Result{}, false, err
		}
		return Result{
			JobID:          jobID,
			RawRecordingID: rawID,
			AssetID:        "",
			Role:           roleRaw,
			Deduplicated:   true,
			Status:         status,
		}, true, nil
	}
	if !errors.Is(rawErr, sql.ErrNoRows) {
		return Result{}, false, rawErr
	}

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
		WHERE (asset_id = ? OR asset_id = ?) AND job_type = 'transcribe'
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
		WHERE asset_id = ? AND job_type = 'transcribe'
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
		WHERE session_id = ? AND job_type = 'transcribe' AND (? = '' OR asset_id = ?)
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
	return strings.Contains(msg, "UNIQUE constraint failed") &&
		(strings.Contains(msg, "audio_assets.sha256") || strings.Contains(msg, "raw_recordings.sha256"))
}
