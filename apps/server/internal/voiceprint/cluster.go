package voiceprint

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

type UnmatchedSample struct {
	EmbeddingID      string
	SessionID        string
	SessionTitle     string
	SessionStartedAt string
	SpeakerLabel     string
	SourceType       string
	SpeechMs         int64
	QualityScore     float64
	SampleStartMs    int64
	SampleEndMs      int64
	CreatedAt        string
	Vector           []float32
}

type ClusterMember struct {
	EmbeddingID      string  `json:"embedding_id"`
	SessionID        string  `json:"session_id"`
	SessionTitle     string  `json:"session_title"`
	SessionStartedAt string  `json:"session_started_at,omitempty"`
	SpeakerLabel     string  `json:"speaker_label"`
	SourceType       string  `json:"source_type"`
	SpeechMs         int64   `json:"speech_ms"`
	QualityScore     float64 `json:"quality_score"`
	SampleStartMs    int64   `json:"sample_start_ms"`
	SampleEndMs      int64   `json:"sample_end_ms"`
	Similarity       float64 `json:"similarity"`
}

type UnmatchedCluster struct {
	ClusterID      string                     `json:"cluster_id"`
	SessionCount   int                        `json:"session_count"`
	TotalSpeechMs  int64                      `json:"total_speech_ms"`
	SourceTypes    map[string]int             `json:"source_types"`
	Representative ClusterMember              `json:"representative"`
	Members        []ClusterMember            `json:"members"`
	SuggestedName  *db.ClusterNameSuggestion  `json:"suggested_name,omitempty"`
	NameCandidates []db.ClusterNameSuggestion `json:"name_candidates,omitempty"`
}

type ClusterSummary struct {
	Threshold            float64            `json:"threshold"`
	TotalSamples         int                `json:"total_samples"`
	MultiSessionClusters int                `json:"multi_session_clusters"`
	SingletonClusters    int                `json:"singleton_clusters"`
	Clusters             []UnmatchedCluster `json:"clusters"`
}

// ClusterUnmatchedSamples performs deterministic read-only clustering over unnamed voiceprint
// embeddings so recurring voices can be surfaced for one-click preview and labeling.
//
// Invariants:
//   - Never assigns two samples from the same session_id to the same cluster.
//   - Requires both cosine(sample, representative) >= threshold and cosine(sample, centroid) >= threshold,
//     preventing chaining drift and aligning cluster membership with what RunRetroactiveMatchTx matches
//     when the representative sample is confirmed.
func ClusterUnmatchedSamples(samples []UnmatchedSample, thresholds MatchThresholds) ClusterSummary {
	th := normalizeThresholds(thresholds)
	threshold := th.LowThreshold

	valid := make([]UnmatchedSample, 0, len(samples))
	for _, s := range samples {
		if len(s.Vector) == 0 || s.SpeechMs < MinUsableSpeechMs {
			continue
		}
		valid = append(valid, s)
	}
	if len(valid) == 0 {
		return ClusterSummary{
			Threshold: threshold,
			Clusters:  []UnmatchedCluster{},
		}
	}

	slices.SortFunc(valid, compareSeedPriority)

	type workingCluster struct {
		seed     UnmatchedSample
		members  []UnmatchedSample
		sessions map[string]bool
		sumVec   []float64
		centroid []float32
	}

	var groups []*workingCluster
	for _, s := range valid {
		bestIdx := -1
		bestScore := -1.0
		for i, g := range groups {
			if len(g.seed.Vector) != len(s.Vector) {
				continue
			}
			if g.sessions[s.SessionID] {
				continue
			}
			seedSim := CosineSimilarity(s.Vector, g.seed.Vector)
			if seedSim < threshold {
				continue
			}
			centSim := CosineSimilarity(s.Vector, g.centroid)
			if centSim < threshold {
				continue
			}
			score := 0.5 * (seedSim + centSim)
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		}

		if bestIdx >= 0 {
			g := groups[bestIdx]
			g.members = append(g.members, s)
			g.sessions[s.SessionID] = true
			for d, v := range s.Vector {
				g.sumVec[d] += float64(v)
			}
			if c, ok := normalizeSumVec(g.sumVec); ok {
				g.centroid = c
			}
			continue
		}

		sumVec := make([]float64, len(s.Vector))
		for d, v := range s.Vector {
			sumVec[d] = float64(v)
		}
		centroid := slices.Clone(s.Vector)
		if c, ok := normalizeSumVec(sumVec); ok {
			centroid = c
		}
		groups = append(groups, &workingCluster{
			seed:     s,
			members:  []UnmatchedSample{s},
			sessions: map[string]bool{s.SessionID: true},
			sumVec:   sumVec,
			centroid: centroid,
		})
	}

	clusters := make([]UnmatchedCluster, 0, len(groups))
	multiCount := 0
	singleCount := 0
	for _, g := range groups {
		rep := toClusterMember(g.seed, 1.0)
		members := make([]ClusterMember, 0, len(g.members))
		members = append(members, rep)
		sourceTypes := map[string]int{}
		var totalSpeechMs int64
		if st := strings.TrimSpace(g.seed.SourceType); st != "" {
			sourceTypes[st]++
		}
		totalSpeechMs += g.seed.SpeechMs

		others := make([]ClusterMember, 0, len(g.members)-1)
		for _, m := range g.members[1:] {
			sim := math.Round(CosineSimilarity(m.Vector, g.seed.Vector)*1e4) / 1e4
			others = append(others, toClusterMember(m, sim))
			if st := strings.TrimSpace(m.SourceType); st != "" {
				sourceTypes[st]++
			}
			totalSpeechMs += m.SpeechMs
		}
		slices.SortFunc(others, func(a, b ClusterMember) int {
			if c := cmp.Compare(b.Similarity, a.Similarity); c != 0 {
				return c
			}
			if c := cmp.Compare(b.QualityScore, a.QualityScore); c != 0 {
				return c
			}
			if c := cmp.Compare(b.SpeechMs, a.SpeechMs); c != 0 {
				return c
			}
			if c := cmp.Compare(b.SessionStartedAt, a.SessionStartedAt); c != 0 {
				return c
			}
			return cmp.Compare(a.EmbeddingID, b.EmbeddingID)
		})
		members = append(members, others...)

		if len(members) >= 2 {
			multiCount++
		} else {
			singleCount++
		}
		clusters = append(clusters, UnmatchedCluster{
			ClusterID:      "cluster-" + g.seed.EmbeddingID,
			SessionCount:   len(members),
			TotalSpeechMs:  totalSpeechMs,
			SourceTypes:    sourceTypes,
			Representative: rep,
			Members:        members,
		})
	}

	slices.SortFunc(clusters, func(a, b UnmatchedCluster) int {
		if c := cmp.Compare(b.SessionCount, a.SessionCount); c != 0 {
			return c
		}
		if c := cmp.Compare(b.TotalSpeechMs, a.TotalSpeechMs); c != 0 {
			return c
		}
		if c := cmp.Compare(b.Representative.QualityScore, a.Representative.QualityScore); c != 0 {
			return c
		}
		return cmp.Compare(a.Representative.EmbeddingID, b.Representative.EmbeddingID)
	})

	return ClusterSummary{
		Threshold:            threshold,
		TotalSamples:         len(valid),
		MultiSessionClusters: multiCount,
		SingletonClusters:    singleCount,
		Clusters:             clusters,
	}
}

func compareSeedPriority(a, b UnmatchedSample) int {
	aPlayable := a.SampleEndMs > a.SampleStartMs
	bPlayable := b.SampleEndMs > b.SampleStartMs
	if aPlayable != bPlayable {
		if aPlayable {
			return -1
		}
		return 1
	}
	aEnroll := a.SpeechMs >= MinEnrollableMs
	bEnroll := b.SpeechMs >= MinEnrollableMs
	if aEnroll != bEnroll {
		if aEnroll {
			return -1
		}
		return 1
	}
	if c := cmp.Compare(b.QualityScore, a.QualityScore); c != 0 {
		return c
	}
	if c := cmp.Compare(b.SpeechMs, a.SpeechMs); c != 0 {
		return c
	}
	if c := cmp.Compare(b.SessionStartedAt, a.SessionStartedAt); c != 0 {
		return c
	}
	if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
		return c
	}
	return cmp.Compare(a.EmbeddingID, b.EmbeddingID)
}

func normalizeSumVec(sumVec []float64) ([]float32, bool) {
	var sumSq float64
	for _, v := range sumVec {
		sumSq += v * v
	}
	if sumSq == 0 || math.IsNaN(sumSq) || math.IsInf(sumSq, 0) {
		return nil, false
	}
	inv := 1.0 / math.Sqrt(sumSq)
	out := make([]float32, len(sumVec))
	for i, v := range sumVec {
		out[i] = float32(v * inv)
	}
	return out, true
}

func toClusterMember(s UnmatchedSample, similarity float64) ClusterMember {
	return ClusterMember{
		EmbeddingID:      s.EmbeddingID,
		SessionID:        s.SessionID,
		SessionTitle:     s.SessionTitle,
		SessionStartedAt: s.SessionStartedAt,
		SpeakerLabel:     s.SpeakerLabel,
		SourceType:       s.SourceType,
		SpeechMs:         s.SpeechMs,
		QualityScore:     math.Round(s.QualityScore*1e4) / 1e4,
		SampleStartMs:    s.SampleStartMs,
		SampleEndMs:      s.SampleEndMs,
		Similarity:       similarity,
	}
}
