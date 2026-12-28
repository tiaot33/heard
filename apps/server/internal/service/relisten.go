package service

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/audioclip"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	MaxRelistenDurationMs        int64 = 60_000
	relistenContextNeighborCount       = 3
	maxRelistenQuestionRunes           = 2000

	ErrCodeAudioPruned          = "audio_pruned"
	ErrCodeRelistenUnconfigured = "relisten_unconfigured"
)

type RelistenAudioExcerptInput struct {
	SessionID string `json:"session_id" jsonschema:"Target session ID"`
	StartMs   int64  `json:"start_ms" jsonschema:"Start offset in milliseconds relative to session start (>= 0)"`
	EndMs     int64  `json:"end_ms" jsonschema:"End offset in milliseconds relative to session start (> start_ms; end_ms - start_ms <= 60000)"`
	Question  string `json:"question" jsonschema:"Specific question or unclear detail to verify by listening to the original audio"`
}

type RelistenAudioExcerptOutput struct {
	SessionID         string `json:"session_id"`
	StartMs           int64  `json:"start_ms"`
	EndMs             int64  `json:"end_ms"`
	StartAt           string `json:"start_at,omitempty"`
	EndAt             string `json:"end_at,omitempty"`
	AudioDurationMs   int64  `json:"audio_duration_ms"`
	ExcerptTranscript string `json:"excerpt_transcript"`
	Answer            string `json:"answer"`
	Confidence        string `json:"confidence"`
	Notes             string `json:"notes,omitempty"`
	Model             string `json:"model,omitempty"`
}

type assetSlicePlan struct {
	asset       db.AudioAsset
	diskPath    string
	fileStartMs int64
	fileEndMs   int64
}

func errAudioPruned(sessionID string) error {
	return &CodedError{
		Code:    ErrCodeAudioPruned,
		Message: fmt.Sprintf("会话 %s 的归档原声已被清理或磁盘文件缺失，无法按需复听（原始逐字稿不受影响）。", sessionID),
		Status:  http.StatusGone,
		Err:     ErrGone,
	}
}

// RelistenAudioExcerpt extracts at most 60 seconds of archived Ogg Opus audio
// for a session interval and asks the configured multimodal audio LLM to listen
// directly to the original recording alongside ±3 sentences of surrounding
// transcript context. Strictly read-only: never modifies transcripts or sessions.
func (s *Service) RelistenAudioExcerpt(ctx context.Context, in RelistenAudioExcerptInput) (RelistenAudioExcerptOutput, error) {
	sessionID := strings.TrimSpace(in.SessionID)
	if sessionID == "" {
		return RelistenAudioExcerptOutput{}, validationErrorf("session_id is required")
	}
	question := strings.TrimSpace(in.Question)
	if question == "" {
		return RelistenAudioExcerptOutput{}, validationErrorf("question is required")
	}
	if utf8.RuneCountInString(question) > maxRelistenQuestionRunes {
		return RelistenAudioExcerptOutput{}, validationErrorf("question exceeds maximum length of %d characters", maxRelistenQuestionRunes)
	}
	if in.StartMs < 0 {
		return RelistenAudioExcerptOutput{}, validationErrorf("start_ms must be >= 0")
	}
	if in.EndMs <= in.StartMs {
		return RelistenAudioExcerptOutput{}, validationErrorf("end_ms must be greater than start_ms")
	}
	requestedDurMs := in.EndMs - in.StartMs
	if requestedDurMs > MaxRelistenDurationMs {
		return RelistenAudioExcerptOutput{}, validationErrorf(
			"requested excerpt duration (%d ms) exceeds maximum allowed limit of %d ms (60 seconds)",
			requestedDurMs, MaxRelistenDurationMs,
		)
	}

	sess, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RelistenAudioExcerptOutput{}, fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return RelistenAudioExcerptOutput{}, fmt.Errorf("get session: %w", err)
	}

	if qFlags, qErr := s.store.GetSessionQualityFlags(ctx, sessionID); qErr == nil && qFlags.AudioPruned {
		return RelistenAudioExcerptOutput{}, errAudioPruned(sessionID)
	}

	assets, err := s.store.ListSessionAudioAssets(ctx, sessionID)
	if err != nil {
		return RelistenAudioExcerptOutput{}, fmt.Errorf("list session audio assets: %w", err)
	}
	if len(assets) == 0 {
		return RelistenAudioExcerptOutput{}, errAudioPruned(sessionID)
	}
	prunedMap, err := s.store.GetAudioAssetPrunedMap(ctx, sessionID)
	if err != nil {
		return RelistenAudioExcerptOutput{}, fmt.Errorf("get audio asset pruned flags: %w", err)
	}

	allPruned := true
	for _, a := range assets {
		if !prunedMap[a.ID] {
			allPruned = false
			break
		}
	}
	if allPruned {
		return RelistenAudioExcerptOutput{}, errAudioPruned(sessionID)
	}

	plans, err := planRelistenAudioSlices(sess, assets, prunedMap, s.resolveDataDir(), in.StartMs, in.EndMs)
	if err != nil {
		return RelistenAudioExcerptOutput{}, err
	}

	relistenLLM := s.currentRelistenLLM()
	if relistenLLM == nil {
		return RelistenAudioExcerptOutput{}, &CodedError{
			Code:    ErrCodeRelistenUnconfigured,
			Message: "未配置支持多模态音频输入的大模型（请先在「方案配置」中开启多模态音频精校模型），暂无法复听原声。",
			Status:  http.StatusServiceUnavailable,
		}
	}

	provName, modelName := resolveProviderIdentity(relistenLLM)
	if provName == "" {
		provName = "openai_compat"
	}

	if dec := s.CheckPaidCloudBudget(ctx, db.UsageStageRelisten, provName); dec.Blocked {
		return RelistenAudioExcerptOutput{}, &CodedError{
			Code:    ErrCodeBudgetExceeded,
			Message: cmp.Or(dec.Message, "今日付费云端额度已达上限，已熔断暂停按需原声复听。"),
			Status:  http.StatusTooManyRequests,
		}
	}

	oggBytes, actualAudioDurMs, err := extractRelistenOggOpus(ctx, s.resolveFFmpegBin(), plans)
	if err != nil {
		return RelistenAudioExcerptOutput{}, fmt.Errorf("extract relisten ogg opus clip: %w", err)
	}

	segs, err := s.store.ListTranscriptSegments(ctx, sessionID)
	if err != nil {
		return RelistenAudioExcerptOutput{}, fmt.Errorf("list transcript segments: %w", err)
	}
	dbSpeakers, err := s.store.ListSessionSpeakers(ctx, sessionID)
	if err != nil {
		return RelistenAudioExcerptOutput{}, fmt.Errorf("list session speakers: %w", err)
	}
	displayNames := make(map[string]string, len(dbSpeakers))
	for _, sp := range dbSpeakers {
		if strings.TrimSpace(sp.DisplayName) != "" {
			displayNames[sp.SpeakerLabel] = strings.TrimSpace(sp.DisplayName)
		}
	}

	beforeLines, excerptLines, afterLines := selectRelistenContext(segs, displayNames, in.StartMs, in.EndMs, relistenContextNeighborCount)

	req := provider.RelistenRequest{
		SessionTitle:  strings.TrimSpace(sess.Title),
		SourceType:    sess.SourceType,
		SourceApp:     sess.SourceApp,
		StartedAt:     sess.StartedAt,
		StartMs:       in.StartMs,
		EndMs:         in.EndMs,
		Question:      question,
		ContextBefore: beforeLines,
		ExcerptLines:  excerptLines,
		ContextAfter:  afterLines,
		AudioData:     oggBytes,
		AudioFormat:   provider.DefaultAudioGroundedFormat,
	}

	start := time.Now()
	llmRes, err := relistenLLM.RelistenAudio(ctx, req)
	latencyMs := llmRes.Usage.LatencyMs
	if latencyMs <= 0 {
		latencyMs = time.Since(start).Milliseconds()
	}

	status, errCode := provider.ClassifyUsageError(err)
	s.RecordUsageEvent(ctx, db.UsageEvent{
		SessionID:        sessionID,
		Stage:            db.UsageStageRelisten,
		Provider:         cmp.Or(llmRes.Usage.Provider, provName),
		Model:            cmp.Or(llmRes.Usage.Model, modelName),
		AudioDurationMs:  actualAudioDurMs,
		InputTokens:      llmRes.Usage.InputTokens,
		AudioInputTokens: llmRes.Usage.AudioInputTokens,
		OutputTokens:     llmRes.Usage.OutputTokens,
		ReasoningTokens:  llmRes.Usage.ReasoningTokens,
		CachedTokens:     llmRes.Usage.CachedTokens,
		LatencyMs:        latencyMs,
		Status:           status,
		ErrorCode:        errCode,
	})
	if err != nil {
		return RelistenAudioExcerptOutput{}, fmt.Errorf("relisten audio via multimodal LLM: %w", err)
	}

	return RelistenAudioExcerptOutput{
		SessionID:         sessionID,
		StartMs:           in.StartMs,
		EndMs:             in.EndMs,
		StartAt:           db.ComputeWallClockRFC3339(sess.StartedAt, in.StartMs),
		EndAt:             db.ComputeWallClockRFC3339(sess.StartedAt, in.EndMs),
		AudioDurationMs:   actualAudioDurMs,
		ExcerptTranscript: llmRes.ExcerptTranscript,
		Answer:            llmRes.Answer,
		Confidence:        llmRes.Confidence,
		Notes:             llmRes.Notes,
		Model:             cmp.Or(llmRes.Usage.Model, modelName),
	}, nil
}

func computeSessionAssetStartMs(sessionStartedAt, assetStartedAt string) int64 {
	sessStart, err1 := time.Parse(time.RFC3339Nano, strings.TrimSpace(sessionStartedAt))
	assetStart, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(assetStartedAt))
	if err1 != nil || err2 != nil {
		return 0
	}
	return max(int64(0), assetStart.Sub(sessStart).Milliseconds())
}

type assetTimelineEntry struct {
	asset        db.AudioAsset
	assetStartMs int64
	assetDurMs   int64
	assetEndMs   int64
}

func planRelistenAudioSlices(
	sess db.Session,
	assets []db.AudioAsset,
	prunedMap map[string]bool,
	dataDir string,
	reqStartMs, reqEndMs int64,
) ([]assetSlicePlan, error) {
	var (
		prevStartMs   int64
		prevEndMs     int64
		maxKnownEndMs int64
		hasKnownEnd   bool
	)

	timeline := make([]assetTimelineEntry, 0, len(assets))
	for i, a := range assets {
		assetStartMs := computeSessionAssetStartMs(sess.StartedAt, a.StartedAt)
		// Defensive fallback if consecutive multi-chunk assets share an identical started_at.
		if i > 0 && assetStartMs == prevStartMs && prevEndMs > prevStartMs {
			assetStartMs = prevEndMs
		}

		assetDurMs := a.DurationMs
		if a.SourceEndMs > a.SourceOffsetMs {
			assetDurMs = a.SourceEndMs - max(int64(0), a.SourceOffsetMs)
		}
		assetEndMs := assetStartMs + assetDurMs
		if assetDurMs > 0 {
			hasKnownEnd = true
			if assetEndMs > maxKnownEndMs {
				maxKnownEndMs = assetEndMs
			}
		}

		prevStartMs = assetStartMs
		prevEndMs = assetEndMs
		timeline = append(timeline, assetTimelineEntry{
			asset:        a,
			assetStartMs: assetStartMs,
			assetDurMs:   assetDurMs,
			assetEndMs:   assetEndMs,
		})
	}

	slices.SortFunc(timeline, func(a, b assetTimelineEntry) int {
		if c := cmp.Compare(a.assetStartMs, b.assetStartMs); c != 0 {
			return c
		}
		if c := cmp.Compare(a.asset.ChunkIndex, b.asset.ChunkIndex); c != 0 {
			return c
		}
		return cmp.Compare(a.asset.ID, b.asset.ID)
	})

	var (
		plans          []assetSlicePlan
		coveredUntilMs = reqStartMs
		plannedTotalMs int64
	)

	for _, entry := range timeline {
		a := entry.asset
		// Advance cursor monotonically so overlapping multi-chunk intervals are never
		// duplicated or pushed over the 60s hard duration cap.
		overlapStart := max(coveredUntilMs, entry.assetStartMs)
		overlapEnd := reqEndMs
		if entry.assetDurMs > 0 {
			overlapEnd = min(reqEndMs, entry.assetEndMs)
		}
		if overlapEnd <= overlapStart {
			continue
		}

		if prunedMap[a.ID] {
			return nil, errAudioPruned(sess.ID)
		}
		diskPath, resolveErr := audioclip.ResolveArchivedAudioPath(dataDir, a.StoragePath)
		if resolveErr != nil {
			return nil, errAudioPruned(sess.ID)
		}

		baseFileOffsetMs := max(int64(0), a.SourceOffsetMs)
		fileStartMs := baseFileOffsetMs + (overlapStart - entry.assetStartMs)
		fileEndMs := baseFileOffsetMs + (overlapEnd - entry.assetStartMs)
		if a.SourceEndMs > a.SourceOffsetMs {
			if fileStartMs >= a.SourceEndMs {
				continue
			}
			fileEndMs = min(fileEndMs, a.SourceEndMs)
		}
		if fileEndMs <= fileStartMs {
			continue
		}

		sliceDurMs := fileEndMs - fileStartMs
		if plannedTotalMs+sliceDurMs > MaxRelistenDurationMs {
			remain := MaxRelistenDurationMs - plannedTotalMs
			if remain <= 0 {
				break
			}
			fileEndMs = fileStartMs + remain
			sliceDurMs = remain
		}

		plans = append(plans, assetSlicePlan{
			asset:       a,
			diskPath:    diskPath,
			fileStartMs: fileStartMs,
			fileEndMs:   fileEndMs,
		})
		plannedTotalMs += sliceDurMs
		coveredUntilMs = overlapStart + sliceDurMs
		if coveredUntilMs >= reqEndMs || plannedTotalMs >= MaxRelistenDurationMs {
			break
		}
	}

	if len(plans) == 0 {
		if hasKnownEnd {
			return nil, validationErrorf("requested interval [%d, %d] ms is outside available session audio range [0, %d] ms", reqStartMs, reqEndMs, maxKnownEndMs)
		}
		return nil, errAudioPruned(sess.ID)
	}
	if plannedTotalMs > MaxRelistenDurationMs {
		return nil, validationErrorf("planned excerpt duration (%d ms) exceeds maximum allowed limit of %d ms (60 seconds)", plannedTotalMs, MaxRelistenDurationMs)
	}
	return plans, nil
}

func extractRelistenOggOpus(ctx context.Context, ffmpegBin string, plans []assetSlicePlan) ([]byte, int64, error) {
	var plannedTotalMs int64
	for _, p := range plans {
		plannedTotalMs += max(int64(0), p.fileEndMs-p.fileStartMs)
	}
	if plannedTotalMs > MaxRelistenDurationMs {
		return nil, 0, validationErrorf("planned excerpt duration (%d ms) exceeds maximum allowed limit of %d ms (60 seconds)", plannedTotalMs, MaxRelistenDurationMs)
	}
	tmpDir, err := os.MkdirTemp("", "heard-relisten-*")
	if err != nil {
		return nil, 0, fmt.Errorf("create relisten temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	var totalDurMs int64
	if len(plans) == 1 {
		p := plans[0]
		outPath := filepath.Join(tmpDir, "excerpt.ogg")
		if err := audioclip.ExtractSpeechClipOpus(ctx, ffmpegBin, p.diskPath, outPath, p.fileStartMs, p.fileEndMs); err != nil {
			return nil, 0, err
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			return nil, 0, err
		}
		if len(raw) < 4 || !bytes.Equal(raw[:4], []byte("OggS")) {
			return nil, 0, errors.New("extracted relisten clip missing OggS header")
		}
		return raw, p.fileEndMs - p.fileStartMs, nil
	}

	// Cross-chunk excerpt: extract each slice as Ogg Opus via hybrid exact -ss, then
	// concatenate into a single 24kHz mono Ogg Opus clip (libopus, zero LGPL).
	partPaths := make([]string, 0, len(plans))
	for idx, p := range plans {
		partPath := filepath.Join(tmpDir, fmt.Sprintf("part-%02d.ogg", idx))
		if err := audioclip.ExtractSpeechClipOpus(ctx, ffmpegBin, p.diskPath, partPath, p.fileStartMs, p.fileEndMs); err != nil {
			return nil, 0, err
		}
		partPaths = append(partPaths, partPath)
		totalDurMs += p.fileEndMs - p.fileStartMs
	}

	mergedPath := filepath.Join(tmpDir, "merged.ogg")
	if err := audioclip.ConcatOggOpusClips(ctx, ffmpegBin, partPaths, mergedPath); err != nil {
		return nil, 0, err
	}

	raw, err := os.ReadFile(mergedPath)
	if err != nil {
		return nil, 0, err
	}
	if len(raw) < 4 || !bytes.Equal(raw[:4], []byte("OggS")) {
		return nil, 0, errors.New("merged relisten clip missing OggS header")
	}
	return raw, totalDurMs, nil
}

func selectRelistenContext(
	segs []db.TranscriptSegment,
	displayNames map[string]string,
	startMs, endMs int64,
	neighborCount int,
) (before, excerpt, after []provider.RelistenContextLine) {
	if len(segs) == 0 {
		return nil, nil, nil
	}

	toLine := func(seg db.TranscriptSegment) provider.RelistenContextLine {
		spk := seg.SpeakerLabel
		if name := displayNames[seg.SpeakerLabel]; name != "" {
			spk = name
		}
		return provider.RelistenContextLine{
			Seq:     seg.Seq,
			Speaker: spk,
			StartMs: seg.StartMs,
			EndMs:   seg.EndMs,
			Text:    seg.EffectiveText(),
		}
	}

	firstOverlap := -1
	lastOverlap := -1
	for i, seg := range segs {
		segEnd := max(seg.StartMs, seg.EndMs)
		overlaps := (segEnd > startMs && seg.StartMs < endMs) ||
			(segEnd == seg.StartMs && seg.StartMs >= startMs && seg.StartMs < endMs)
		if overlaps {
			if firstOverlap < 0 {
				firstOverlap = i
			}
			lastOverlap = i
			excerpt = append(excerpt, toLine(seg))
		}
	}

	if firstOverlap >= 0 {
		beforeStart := max(0, firstOverlap-neighborCount)
		for i := beforeStart; i < firstOverlap; i++ {
			before = append(before, toLine(segs[i]))
		}
		afterEnd := min(len(segs), lastOverlap+1+neighborCount)
		for i := lastOverlap + 1; i < afterEnd; i++ {
			after = append(after, toLine(segs[i]))
		}
		return before, excerpt, after
	}

	// No transcript segments overlap the requested interval (e.g. missed ASR speech):
	// take up to neighborCount segments immediately before startMs and after startMs.
	splitIdx := len(segs)
	for i, seg := range segs {
		if seg.StartMs >= startMs {
			splitIdx = i
			break
		}
	}
	beforeStart := max(0, splitIdx-neighborCount)
	for i := beforeStart; i < splitIdx; i++ {
		before = append(before, toLine(segs[i]))
	}
	afterEnd := min(len(segs), splitIdx+neighborCount)
	for i := splitIdx; i < afterEnd; i++ {
		after = append(after, toLine(segs[i]))
	}
	return before, nil, after
}
