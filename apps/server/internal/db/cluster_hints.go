package db

import (
	"context"
	"fmt"
	"math"
	"strings"
)

const (
	maxClusterHintBatchMembers = 200
	maxClusterNameCandidates   = 3
)

type ClusterMemberRef struct {
	ClusterID    string
	SessionID    string
	SpeakerLabel string
}

type ClusterNameSuggestion struct {
	DisplayName   string  `json:"display_name"`
	HitSessions   int     `json:"hit_sessions"`
	AvgConfidence float64 `json:"avg_confidence,omitzero"`
}

// AggregateClusterNameSuggestions runs pure-SQL aggregation over existing rename_speaker drafts
// (including LLM speaker_hints stored as source='pipeline' drafts) for the given unmatched voiceprint
// cluster members. Zero extra LLM calls are made.
//
// Rules:
//   - Excludes rejected drafts and skips any (session_id, speaker_label, display_name) explicitly rejected.
//   - Excludes members already confirmed or dismissed in session_speakers.
//   - Ranks by distinct hit_sessions DESC, avg_confidence DESC, most recent draft DESC, display_name ASC.
func (s *Store) AggregateClusterNameSuggestions(ctx context.Context, members []ClusterMemberRef) (map[string][]ClusterNameSuggestion, error) {
	result := make(map[string][]ClusterNameSuggestion)
	if len(members) == 0 {
		return result, nil
	}

	// Group by cluster_id so a cluster is never split across SQL batches.
	byCluster := make(map[string][]ClusterMemberRef)
	clusterOrder := make([]string, 0)
	for _, m := range members {
		cid := strings.TrimSpace(m.ClusterID)
		sid := strings.TrimSpace(m.SessionID)
		lbl := strings.TrimSpace(m.SpeakerLabel)
		if cid == "" || sid == "" || lbl == "" {
			continue
		}
		if _, exists := byCluster[cid]; !exists {
			clusterOrder = append(clusterOrder, cid)
		}
		byCluster[cid] = append(byCluster[cid], ClusterMemberRef{
			ClusterID:    cid,
			SessionID:    sid,
			SpeakerLabel: lbl,
		})
	}
	if len(clusterOrder) == 0 {
		return result, nil
	}

	var batch []ClusterMemberRef
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := s.queryClusterNameSuggestionsBatch(ctx, batch, result); err != nil {
			return err
		}
		batch = batch[:0]
		return nil
	}

	for _, cid := range clusterOrder {
		cMembers := byCluster[cid]
		if len(batch) > 0 && len(batch)+len(cMembers) > maxClusterHintBatchMembers {
			if err := flush(); err != nil {
				return nil, err
			}
		}
		batch = append(batch, cMembers...)
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) queryClusterNameSuggestionsBatch(
	ctx context.Context,
	batch []ClusterMemberRef,
	out map[string][]ClusterNameSuggestion,
) error {
	var (
		valuesSQL strings.Builder
		args      = make([]any, 0, len(batch)*3)
	)
	for i, m := range batch {
		if i > 0 {
			valuesSQL.WriteString(", ")
		}
		valuesSQL.WriteString("(?, ?, ?)")
		args = append(args, m.ClusterID, m.SessionID, m.SpeakerLabel)
	}

	query := `
		WITH cluster_members(cluster_id, session_id, speaker_label) AS (
			VALUES ` + valuesSQL.String() + `
		),
		rejected_names AS (
			SELECT
				cm.cluster_id,
				d.session_id,
				cm.speaker_label,
				LOWER(TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), ''))) AS norm_name
			FROM cluster_members cm
			JOIN edit_drafts d
			  ON d.session_id = cm.session_id
			 AND d.edit_type = 'rename_speaker'
			 AND d.status = 'rejected'
			 AND TRIM(COALESCE(json_extract(d.payload_json, '$.speaker_label'), '')) = cm.speaker_label
			WHERE TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), '')) != ''
		),
		member_hints AS (
			SELECT
				cm.cluster_id,
				d.session_id,
				cm.speaker_label,
				TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), '')) AS display_name,
				LOWER(TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), ''))) AS norm_name,
				MAX(COALESCE(CAST(json_extract(d.payload_json, '$.confidence') AS REAL), 0.0)) AS confidence,
				MAX(d.created_at) AS last_seen_at
			FROM cluster_members cm
			JOIN edit_drafts d
			  ON d.session_id = cm.session_id
			 AND d.edit_type = 'rename_speaker'
			 AND d.status IN ('pending_review', 'approved')
			 AND TRIM(COALESCE(json_extract(d.payload_json, '$.speaker_label'), '')) = cm.speaker_label
			LEFT JOIN session_speakers ss
			  ON ss.session_id = cm.session_id
			 AND ss.speaker_label = cm.speaker_label
			WHERE TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), '')) != ''
			  AND COALESCE(ss.speaker_id, '') = ''
			  AND COALESCE(ss.confirmed_at, '') = ''
			  AND COALESCE(ss.resolution_source, '') != 'dismissed'
			  AND NOT EXISTS (
				SELECT 1 FROM rejected_names r
				WHERE r.cluster_id = cm.cluster_id
				  AND r.session_id = cm.session_id
				  AND r.speaker_label = cm.speaker_label
				  AND r.norm_name = LOWER(TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), '')))
			  )
			GROUP BY
				cm.cluster_id,
				d.session_id,
				cm.speaker_label,
				LOWER(TRIM(COALESCE(json_extract(d.payload_json, '$.display_name'), '')))
		)
		SELECT
			cluster_id,
			MAX(display_name) AS display_name,
			COUNT(DISTINCT session_id) AS hit_sessions,
			COALESCE(AVG(CASE WHEN confidence > 0 THEN confidence END), 0.0) AS avg_confidence,
			MAX(last_seen_at) AS last_seen_at
		FROM member_hints
		GROUP BY cluster_id, norm_name
		ORDER BY cluster_id ASC, hit_sessions DESC, avg_confidence DESC, last_seen_at DESC, display_name ASC
	`

	rows, err := s.reader.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("aggregate cluster name suggestions: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			clusterID   string
			displayName string
			hitSessions int
			avgConf     float64
			lastSeenAt  string
		)
		if err := rows.Scan(&clusterID, &displayName, &hitSessions, &avgConf, &lastSeenAt); err != nil {
			return fmt.Errorf("scan cluster name suggestion: %w", err)
		}
		if hitSessions <= 0 || strings.TrimSpace(displayName) == "" {
			continue
		}
		if len(out[clusterID]) >= maxClusterNameCandidates {
			continue
		}
		roundedConf := math.Round(avgConf*1e4) / 1e4
		out[clusterID] = append(out[clusterID], ClusterNameSuggestion{
			DisplayName:   strings.TrimSpace(displayName),
			HitSessions:   hitSessions,
			AvgConfidence: roundedConf,
		})
	}
	return rows.Err()
}
