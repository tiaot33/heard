package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/dedup"
)

const dedupCandidateMargin = 5 * time.Minute

type dedupSessionMeta struct {
	id               string
	kind             string
	startedAt        time.Time
	endedAt          time.Time
	durationMs       int64
	status           string
	timestampTrusted bool
	duplicateOf      string
	dedupDismissed   bool
}

func (m dedupSessionMeta) eligibleForDedup() bool {
	return m.status == "done" && m.kind != SessionKindMediaOrNoise && !m.dedupDismissed && m.timestampTrusted
}

func ReconcileSessionDuplicatesTx(ctx context.Context, tx *sql.Tx, sessionID, nowStr string) error {
	target, ok, err := loadDedupSessionMetaTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	isDual, err := sessionIsDualTrackTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}

	// Collect the initial seed set of non-dual sessions that may be affected by target:
	// - target itself (if non-dual)
	// - any direct duplicate children of target
	// - target's current parent (if non-dual)
	// - any non-dual sessions overlapping target's ±dedupCandidateMargin window
	byID := make(map[string]dedupSessionMeta)
	minStart := target.startedAt
	maxEnd := target.endedAt
	addSeed := func(m dedupSessionMeta) {
		if _, exists := byID[m.id]; exists {
			return
		}
		byID[m.id] = m
		if m.startedAt.Before(minStart) {
			minStart = m.startedAt
		}
		if m.endedAt.After(maxEnd) {
			maxEnd = m.endedAt
		}
	}

	if !isDual {
		addSeed(target)
	}
	if target.duplicateOf != "" {
		parentDual, err := sessionIsDualTrackTx(ctx, tx, target.duplicateOf)
		if err != nil {
			return err
		}
		if !parentDual {
			if parent, ok, err := loadDedupSessionMetaTx(ctx, tx, target.duplicateOf); err != nil {
				return err
			} else if ok {
				addSeed(parent)
			}
		}
	}

	// Direct duplicate children of target (regardless of window, e.g. if timestamps changed)
	childRows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.kind, s.started_at, s.ended_at, s.duration_ms, s.status,
		       s.timestamp_trusted, s.duplicate_of_session_id, s.dedup_dismissed
		FROM sessions s
		WHERE s.duplicate_of_session_id = ?
		  AND NOT EXISTS (
		      SELECT 1 FROM audio_assets a
		      WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
		  )
		ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
	`, sessionID)
	if err != nil {
		return fmt.Errorf("query direct duplicate children for %s: %w", sessionID, err)
	}
	children, err := collectDedupSessionMetas(childRows)
	if err != nil {
		return err
	}
	for _, ch := range children {
		addSeed(ch)
	}

	// Query overlapping non-dual sessions around [minStart - margin, maxEnd + margin].
	if err := loadOverlappingNonDualIntoMapTx(ctx, tx, minStart, maxEnd, byID, &minStart, &maxEnd); err != nil {
		return err
	}

	// One additional expansion pass so peers of newly added siblings are reconciled together.
	if err := loadOverlappingNonDualIntoMapTx(ctx, tx, minStart, maxEnd, byID, &minStart, &maxEnd); err != nil {
		return err
	}

	if len(byID) == 0 {
		return nil
	}

	nonDuals := make([]dedupSessionMeta, 0, len(byID))
	for _, m := range byID {
		nonDuals = append(nonDuals, m)
	}
	slices.SortFunc(nonDuals, func(a, b dedupSessionMeta) int {
		if c := a.startedAt.Compare(b.startedAt); c != 0 {
			return c
		}
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})

	return reconcileNonDualGroupTx(ctx, tx, sessionID, isDual, nonDuals, nowStr)
}

// ReconcileWindowNonDualDuplicatesTx reconciles all non-dual sessions overlapping
// [startedAt - margin, endedAt + margin], used e.g. after deleting a session.
func ReconcileWindowNonDualDuplicatesTx(ctx context.Context, tx *sql.Tx, startedAt, endedAt time.Time, nowStr string) error {
	byID := make(map[string]dedupSessionMeta)
	minStart := startedAt
	maxEnd := endedAt
	if err := loadOverlappingNonDualIntoMapTx(ctx, tx, minStart, maxEnd, byID, &minStart, &maxEnd); err != nil {
		return err
	}
	if len(byID) == 0 {
		return nil
	}
	nonDuals := make([]dedupSessionMeta, 0, len(byID))
	for _, m := range byID {
		nonDuals = append(nonDuals, m)
	}
	slices.SortFunc(nonDuals, func(a, b dedupSessionMeta) int {
		if c := a.startedAt.Compare(b.startedAt); c != 0 {
			return c
		}
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	return reconcileNonDualGroupTx(ctx, tx, "", true, nonDuals, nowStr)
}

func loadOverlappingNonDualIntoMapTx(
	ctx context.Context,
	tx *sql.Tx,
	windowStart, windowEnd time.Time,
	byID map[string]dedupSessionMeta,
	minStart, maxEnd *time.Time,
) error {
	winStart := FormatTimestamp(windowStart.Add(-dedupCandidateMargin))
	winEnd := FormatTimestamp(windowEnd.Add(dedupCandidateMargin))
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.kind, s.started_at, s.ended_at, s.duration_ms, s.status,
		       s.timestamp_trusted, s.duplicate_of_session_id, s.dedup_dismissed
		FROM sessions s
		WHERE NOT EXISTS (
		      SELECT 1 FROM audio_assets a
		      WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
		  )
		  AND (
		      (s.status = 'done' AND s.timestamp_trusted = 1 AND s.kind != ? AND s.dedup_dismissed = 0)
		      OR s.duplicate_of_session_id != ''
		  )
		  AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
		  AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
		ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
	`, SessionKindMediaOrNoise, winStart, winEnd)
	if err != nil {
		return fmt.Errorf("query overlapping non-dual sessions for dedup: %w", err)
	}
	metas, err := collectDedupSessionMetas(rows)
	if err != nil {
		return err
	}
	for _, m := range metas {
		if _, exists := byID[m.id]; exists {
			continue
		}
		byID[m.id] = m
		if m.startedAt.Before(*minStart) {
			*minStart = m.startedAt
		}
		if m.endedAt.After(*maxEnd) {
			*maxEnd = m.endedAt
		}
	}
	return nil
}

func reconcileNonDualGroupTx(ctx context.Context, tx *sql.Tx, triggerSessionID string, triggerIsDual bool, nonDuals []dedupSessionMeta, nowStr string) error {
	segCache := make(map[string][]dedup.Segment, len(nonDuals))
	loadSegs := func(sid string) ([]dedup.Segment, error) {
		if cached, ok := segCache[sid]; ok {
			return cached, nil
		}
		segs, err := loadDedupSegmentsTx(ctx, tx, sid)
		if err != nil {
			return nil, err
		}
		segCache[sid] = segs
		return segs, nil
	}

	desiredDupOf := make(map[string]string, len(nonDuals))
	var tier2Pool []dedup.CrossSourceCandidate

	// Tier 1: Dual-track sessions always beat non-dual sessions.
	for _, ext := range nonDuals {
		if !ext.eligibleForDedup() {
			desiredDupOf[ext.id] = ""
			continue
		}

		// When reconciling an unrelated non-dual session update, preserve existing Tier 1
		// bindings to unaffected live dual-track primaries (non-dual updates cannot alter
		// dual-track union coverage).
		if triggerSessionID != "" && !triggerIsDual && ext.duplicateOf != "" && ext.id != triggerSessionID && ext.duplicateOf != triggerSessionID {
			if ok, err := isLiveEligibleDualPrimaryTx(ctx, tx, ext.duplicateOf); err != nil {
				return err
			} else if ok {
				desiredDupOf[ext.id] = ext.duplicateOf
				continue
			}
		}

		dualPrimary, err := matchDualTrackPrimaryTx(ctx, tx, ext, loadSegs)
		if err != nil {
			return err
		}
		if dualPrimary != "" {
			desiredDupOf[ext.id] = dualPrimary
			continue
		}

		// Not covered by any dual-track session -> eligible for Tier 2 non-dual cross-source dedup.
		extSegs, err := loadSegs(ext.id)
		if err != nil {
			return err
		}
		desiredDupOf[ext.id] = ""
		if len(extSegs) > 0 {
			tier2Pool = append(tier2Pool, dedup.CrossSourceCandidate{
				Input: dedup.SessionInput{
					SessionID: ext.id,
					StartedAt: ext.startedAt,
					EndedAt:   ext.endedAt,
					Segments:  extSegs,
				},
				DurationMs:       ext.durationMs,
				TimestampTrusted: ext.timestampTrusted,
				SpeakerCount:     dedup.CountDistinctSpeakers(extSegs),
				EffectiveChars:   dedup.ComputeEffectiveChars(extSegs),
			})
		}
	}

	// Tier 2: Non-dual vs non-dual cross-source deduplication (e.g. Plaud + Anker).
	if len(tier2Pool) >= 2 {
		folded := dedup.ResolveNonDualDuplicates(tier2Pool, dedup.DefaultOptions())
		for dupID, primaryID := range folded {
			desiredDupOf[dupID] = primaryID
		}
	}

	for _, ext := range nonDuals {
		newDupOf := desiredDupOf[ext.id]
		if newDupOf != ext.duplicateOf {
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET duplicate_of_session_id = ?, updated_at = ?
				WHERE id = ?
			`, newDupOf, nowStr, ext.id); err != nil {
				return fmt.Errorf("update duplicate_of_session_id for %s: %w", ext.id, err)
			}
		}
	}
	return nil
}

func matchDualTrackPrimaryTx(
	ctx context.Context,
	tx *sql.Tx,
	ext dedupSessionMeta,
	loadSegs func(string) ([]dedup.Segment, error),
) (string, error) {
	winStart := FormatTimestamp(ext.startedAt.Add(-dedupCandidateMargin))
	winEnd := FormatTimestamp(ext.endedAt.Add(dedupCandidateMargin))
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id, s.kind, s.started_at, s.ended_at, s.duration_ms, s.status,
		       s.timestamp_trusted, s.duplicate_of_session_id, s.dedup_dismissed
		FROM sessions s
		WHERE s.id != ?
		  AND s.status = 'done'
		  AND s.timestamp_trusted = 1
		  AND s.kind != ?
		  AND EXISTS (
		      SELECT 1 FROM audio_assets a
		      WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
		  )
		  AND unixepoch(s.ended_at, 'subsec') >= unixepoch(?, 'subsec')
		  AND unixepoch(s.started_at, 'subsec') <= unixepoch(?, 'subsec')
		ORDER BY unixepoch(s.started_at, 'subsec') ASC, s.id ASC
	`, ext.id, SessionKindMediaOrNoise, winStart, winEnd)
	if err != nil {
		return "", fmt.Errorf("query candidate dual sessions for %s: %w", ext.id, err)
	}
	dualMetas, err := collectDedupSessionMetas(rows)
	if err != nil {
		return "", err
	}
	if len(dualMetas) == 0 {
		return "", nil
	}

	extSegs, err := loadSegs(ext.id)
	if err != nil {
		return "", err
	}
	if len(extSegs) == 0 {
		return "", nil
	}

	dualInputs := make([]dedup.SessionInput, 0, len(dualMetas))
	for _, dm := range dualMetas {
		dSegs, err := loadSegs(dm.id)
		if err != nil {
			return "", err
		}
		if len(dSegs) == 0 {
			continue
		}
		dualInputs = append(dualInputs, dedup.SessionInput{
			SessionID: dm.id,
			StartedAt: dm.startedAt,
			EndedAt:   dm.endedAt,
			Segments:  dSegs,
		})
	}
	if len(dualInputs) == 0 {
		return "", nil
	}

	res := dedup.Analyze(dedup.SessionInput{
		SessionID: ext.id,
		StartedAt: ext.startedAt,
		EndedAt:   ext.endedAt,
		Segments:  extSegs,
	}, dualInputs, dedup.DefaultOptions())
	if res.IsDuplicate {
		return res.PrimaryDualSessionID, nil
	}
	return "", nil
}

func collectDedupSessionMetas(rows *sql.Rows) ([]dedupSessionMeta, error) {
	var out []dedupSessionMeta
	for rows.Next() {
		meta, valid, scanErr := scanDedupSessionMeta(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan candidate session: %w", scanErr)
		}
		if valid {
			out = append(out, meta)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate candidate sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close candidate sessions: %w", err)
	}
	return out, nil
}

func sessionIsDualTrackTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var isDual bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM audio_assets
			WHERE session_id = ? AND role = 'primary' AND channel_layout = 'dual_me_remote'
		)
	`, sessionID).Scan(&isDual); err != nil {
		return false, fmt.Errorf("check dual-track session %s: %w", sessionID, err)
	}
	return isDual, nil
}

func loadDedupSessionMetaTx(ctx context.Context, tx *sql.Tx, sessionID string) (dedupSessionMeta, bool, error) {
	row := tx.QueryRowContext(ctx, `
		SELECT id, kind, started_at, ended_at, duration_ms, status,
		       timestamp_trusted, duplicate_of_session_id, dedup_dismissed
		FROM sessions
		WHERE id = ?
	`, sessionID)
	meta, valid, err := scanDedupSessionMeta(row)
	if errors.Is(err, sql.ErrNoRows) {
		return dedupSessionMeta{}, false, nil
	}
	if err != nil {
		return dedupSessionMeta{}, false, fmt.Errorf("load dedup session meta %s: %w", sessionID, err)
	}
	return meta, valid, nil
}

func scanDedupSessionMeta(scanner interface{ Scan(...any) error }) (dedupSessionMeta, bool, error) {
	var (
		meta            dedupSessionMeta
		startedRaw      string
		endedRaw        string
		durationMs      int64
		tsTrustedInt    int
		dedupDismissInt int
	)
	if err := scanner.Scan(
		&meta.id, &meta.kind, &startedRaw, &endedRaw, &durationMs, &meta.status,
		&tsTrustedInt, &meta.duplicateOf, &dedupDismissInt,
	); err != nil {
		return dedupSessionMeta{}, false, err
	}
	st, ok := parseTimestamp(startedRaw)
	if !ok {
		return dedupSessionMeta{}, false, nil
	}
	et, etOK := parseTimestamp(endedRaw)
	if !etOK || et.Before(st) {
		if durationMs > 0 {
			et = st.Add(time.Duration(durationMs) * time.Millisecond)
		} else {
			et = st
		}
	}
	meta.startedAt = st
	meta.endedAt = et
	meta.durationMs = durationMs
	if meta.durationMs <= 0 {
		meta.durationMs = et.Sub(st).Milliseconds()
	}
	meta.timestampTrusted = tsTrustedInt != 0
	meta.dedupDismissed = dedupDismissInt != 0
	return meta, true, nil
}

func loadDedupSegmentsTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]dedup.Segment, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, speaker_label, channel, start_ms, end_ms, COALESCE(NULLIF(corrected_text, ''), text)
		FROM transcript_segments
		WHERE session_id = ?
		ORDER BY start_ms ASC, end_ms ASC, id ASC
	`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load dedup segments for %s: %w", sessionID, err)
	}
	defer rows.Close()

	var segs []dedup.Segment
	for rows.Next() {
		var seg dedup.Segment
		if err := rows.Scan(&seg.ID, &seg.SpeakerLabel, &seg.Channel, &seg.StartMs, &seg.EndMs, &seg.Text); err != nil {
			return nil, fmt.Errorf("scan dedup segment for %s: %w", sessionID, err)
		}
		segs = append(segs, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate dedup segments for %s: %w", sessionID, err)
	}
	return segs, nil
}

func isLiveEligibleDualPrimaryTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var ok bool
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS(
			SELECT 1
			FROM sessions s
			WHERE s.id = ?
			  AND s.status = 'done'
			  AND s.kind != ?
			  AND s.timestamp_trusted = 1
			  AND EXISTS (
			      SELECT 1 FROM audio_assets a
			      WHERE a.session_id = s.id AND a.role = 'primary' AND a.channel_layout = 'dual_me_remote'
			  )
		)
	`, sessionID, SessionKindMediaOrNoise).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("check live dual primary %s: %w", sessionID, err)
	}
	return ok, nil
}
