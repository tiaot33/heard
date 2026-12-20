package voiceprint

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
)

type GallerySample struct {
	ID           string
	SessionID    string
	SpeakerID    string
	DisplayName  string
	IsSelf       bool
	SourceType   string
	Vector       []float32
	SpeechMs     int64
	QualityScore float64
}

func FilterGalleryExcludeSelf(gallery []GallerySample) []GallerySample {
	if len(gallery) == 0 {
		return nil
	}
	out := make([]GallerySample, 0, len(gallery))
	for _, s := range gallery {
		if s.IsSelf {
			continue
		}
		out = append(out, s)
	}
	return out
}

func FilterGalleryExcludeSession(gallery []GallerySample, sessionID string) []GallerySample {
	sessionID = strings.TrimSpace(sessionID)
	if len(gallery) == 0 || sessionID == "" {
		return gallery
	}
	out := make([]GallerySample, 0, len(gallery))
	for _, s := range gallery {
		if strings.TrimSpace(s.SessionID) == sessionID {
			continue
		}
		out = append(out, s)
	}
	return out
}

type MatchCandidate struct {
	SpeakerID   string  `json:"speaker_id"`
	DisplayName string  `json:"display_name"`
	IsSelf      bool    `json:"is_self,omitzero"`
	Score       float64 `json:"score"`
	SameDevice  bool    `json:"same_device,omitzero"`
	SampleCount int     `json:"sample_count"`
}

type MatchThresholds struct {
	HighThreshold float64
	LowThreshold  float64
	MinMargin     float64
	AutoBindSelf  bool
	TopK          int
}

func DefaultMatchThresholds() MatchThresholds {
	return MatchThresholds{
		HighThreshold: DefaultHighThresh,
		LowThreshold:  DefaultLowThresh,
		MinMargin:     DefaultMinMargin,
		AutoBindSelf:  true,
		TopK:          DefaultTopK,
	}
}

func normalizeThresholds(t MatchThresholds) MatchThresholds {
	def := DefaultMatchThresholds()
	if t.HighThreshold <= 0 || t.HighThreshold > 1 || math.IsNaN(t.HighThreshold) || math.IsInf(t.HighThreshold, 0) {
		t.HighThreshold = def.HighThreshold
	}
	if t.LowThreshold <= 0 || t.LowThreshold >= t.HighThreshold || math.IsNaN(t.LowThreshold) || math.IsInf(t.LowThreshold, 0) {
		t.LowThreshold = min(def.LowThreshold, t.HighThreshold-0.05)
	}
	if t.MinMargin < 0 || t.MinMargin >= 1 || math.IsNaN(t.MinMargin) || math.IsInf(t.MinMargin, 0) {
		t.MinMargin = def.MinMargin
	}
	if t.TopK <= 0 {
		t.TopK = def.TopK
	}
	return t
}

type DecisionAction string

const (
	ActionAutoBindSelf   DecisionAction = "auto_bind_self"
	ActionDraftRename    DecisionAction = "draft_rename"
	ActionLeaveUnmatched DecisionAction = "leave_unmatched"
)

type LLMHint struct {
	DisplayName string
	Reason      string
}

type MatchDecision struct {
	Action         DecisionAction
	Best           *MatchCandidate
	Second         *MatchCandidate
	Margin         float64
	Candidates     []MatchCandidate
	HighConfidence bool
	Conflict       bool
	ConflictReason string
	Attribution    string
	StoreUnmatched bool
}

func ScoreGallery(probe []float32, probeSourceType string, gallery []GallerySample, topK int) []MatchCandidate {
	if len(probe) == 0 || len(gallery) == 0 {
		return nil
	}
	if topK <= 0 {
		topK = DefaultTopK
	}
	probeSourceType = strings.TrimSpace(probeSourceType)

	type spkGroup struct {
		speakerID   string
		displayName string
		isSelf      bool
		sameScores  []float64
		allScores   []float64
	}
	groups := make(map[string]*spkGroup)
	for _, sample := range gallery {
		if sample.SpeakerID == "" || len(sample.Vector) != len(probe) {
			continue
		}
		g, ok := groups[sample.SpeakerID]
		if !ok {
			g = &spkGroup{
				speakerID:   sample.SpeakerID,
				displayName: sample.DisplayName,
				isSelf:      sample.IsSelf,
			}
			groups[sample.SpeakerID] = g
		}
		sim := CosineSimilarity(probe, sample.Vector)
		g.allScores = append(g.allScores, sim)
		if probeSourceType != "" && strings.TrimSpace(sample.SourceType) == probeSourceType {
			g.sameScores = append(g.sameScores, sim)
		}
	}

	candidates := make([]MatchCandidate, 0, len(groups))
	for _, g := range groups {
		if len(g.allScores) == 0 {
			continue
		}
		allScore := topKMean(g.allScores, topK)
		score := allScore
		sameDevice := false
		if len(g.sameScores) > 0 {
			sameScore := topKMean(g.sameScores, topK)
			w := float64(min(len(g.sameScores), topK)) / float64(topK)
			blended := w*sameScore + (1.0-w)*allScore
			if blended > score {
				score = blended
			}
			sameDevice = sameScore >= allScore
		}
		mean := math.Round(score*1e4) / 1e4
		candidates = append(candidates, MatchCandidate{
			SpeakerID:   g.speakerID,
			DisplayName: g.displayName,
			IsSelf:      g.isSelf,
			Score:       mean,
			SameDevice:  sameDevice,
			SampleCount: len(g.allScores),
		})
	}

	slices.SortFunc(candidates, func(a, b MatchCandidate) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		if c := cmp.Compare(b.SampleCount, a.SampleCount); c != 0 {
			return c
		}
		return cmp.Compare(a.SpeakerID, b.SpeakerID)
	})
	return candidates
}

func topKMean(scores []float64, topK int) float64 {
	if len(scores) == 0 {
		return 0
	}
	sorted := slices.Clone(scores)
	slices.SortFunc(sorted, func(a, b float64) int {
		return cmp.Compare(b, a)
	})
	k := min(topK, len(sorted))
	var sum float64
	for i := range k {
		sum += sorted[i]
	}
	return sum / float64(k)
}

func EvaluateMatch(
	probe []float32,
	probeSourceType string,
	speechMs int64,
	gallery []GallerySample,
	llmHint *LLMHint,
	thresholds MatchThresholds,
) MatchDecision {
	th := normalizeThresholds(thresholds)
	if speechMs < MinUsableSpeechMs || len(probe) == 0 {
		return MatchDecision{
			Action:         ActionLeaveUnmatched,
			StoreUnmatched: false,
		}
	}

	ranked := ScoreGallery(probe, probeSourceType, gallery, th.TopK)
	if len(ranked) == 0 {
		return MatchDecision{
			Action:         ActionLeaveUnmatched,
			StoreUnmatched: speechMs >= MinEnrollableMs,
		}
	}

	top3 := ranked
	if len(top3) > 3 {
		top3 = top3[:3]
	}
	best := ranked[0]
	var (
		second      *MatchCandidate
		secondScore float64
	)
	if len(ranked) >= 2 {
		s := ranked[1]
		second = &s
		secondScore = s.Score
	}
	margin := math.Round((best.Score-secondScore)*1e4) / 1e4

	if best.Score < th.LowThreshold {
		return MatchDecision{
			Action:         ActionLeaveUnmatched,
			Best:           &best,
			Second:         second,
			Margin:         margin,
			Candidates:     top3,
			StoreUnmatched: speechMs >= MinEnrollableMs,
		}
	}

	attribution := "voiceprint"
	conflict := false
	conflictReason := ""
	if llmHint != nil && strings.TrimSpace(llmHint.DisplayName) != "" {
		if namesAgree(best, llmHint.DisplayName) {
			attribution = "hybrid"
		} else {
			conflict = true
			conflictReason = fmt.Sprintf(
				"声纹候选「%s」(%.2f) 与 LLM 推断「%s」不一致，请试听确认",
				best.DisplayName,
				best.Score,
				strings.TrimSpace(llmHint.DisplayName),
			)
		}
	}

	highConf := best.Score >= th.HighThreshold && margin >= th.MinMargin && speechMs >= MinEnrollableMs
	if highConf && best.IsSelf && th.AutoBindSelf && !conflict {
		return MatchDecision{
			Action:         ActionAutoBindSelf,
			Best:           &best,
			Second:         second,
			Margin:         margin,
			Candidates:     top3,
			HighConfidence: true,
			Attribution:    attribution,
			StoreUnmatched: true,
		}
	}

	return MatchDecision{
		Action:         ActionDraftRename,
		Best:           &best,
		Second:         second,
		Margin:         margin,
		Candidates:     top3,
		HighConfidence: highConf && !conflict,
		Conflict:       conflict,
		ConflictReason: conflictReason,
		Attribution:    attribution,
		StoreUnmatched: speechMs >= MinEnrollableMs,
	}
}

func namesAgree(cand MatchCandidate, hintName string) bool {
	h := strings.TrimSpace(hintName)
	c := strings.TrimSpace(cand.DisplayName)
	if h == "" || c == "" {
		return false
	}
	if strings.EqualFold(c, h) {
		return true
	}
	if cand.IsSelf && (h == "我" || h == "[我]" || strings.EqualFold(h, "me") || strings.EqualFold(h, "self")) {
		return true
	}
	return false
}
