package pipeline

import (
	"cmp"
	"context"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

// DefaultWindowStitchThreshold is the conservative cosine similarity floor for
// merging two speaker labels across distinct ASR windows of the same session.
const DefaultWindowStitchThreshold = voiceprint.DefaultHighThresh

// WindowSpeakerEmbedding holds an L2-normalized voiceprint vector extracted
// for one window-namespaced speaker label (e.g. "w1_spk_0") inside a session.
type WindowSpeakerEmbedding struct {
	Label        string
	WindowIndex  int
	Vector       []float32
	SpeechMs     int64
	QualityScore float64
}

// parseWindowSpeakerLabel parses window-namespaced labels emitted by
// transcribeTrackWithWindows ("w<N>_<local>"), rejecting malformed prefixes
// such as leading-zero indices ("w01_spk_0") or empty local names.
func parseWindowSpeakerLabel(label string) (windowIdx int, localLabel string, ok bool) {
	trimmed := strings.TrimSpace(label)
	if !strings.HasPrefix(trimmed, "w") {
		return 0, "", false
	}
	digits, rest, found := strings.Cut(trimmed[1:], "_")
	if !found || digits == "" || rest == "" {
		return 0, "", false
	}
	idx, err := strconv.Atoi(digits)
	if err != nil || idx < 0 || strconv.Itoa(idx) != digits {
		return 0, "", false
	}
	return idx, rest, true
}

// MatchWindowSpeakers maps speaker labels from later ASR windows (w1_*, w2_*, ...)
// back to a unified canonical label from an earlier window when their voiceprints
// match with high confidence.
//
// Invariants:
//   - Labels from the same window (same WindowIndex) are NEVER merged, directly or
//     transitively.
//   - Matching between a window's speakers and existing speaker groups is strictly
//     one-to-one exclusive.
//   - Merging requires both cosine(sample, groupSeed) >= threshold and
//     cosine(sample, groupCentroid) >= threshold to prevent multi-window chaining drift.
//
// Deliberate simplification: each window uses greedy highest-similarity-first
// one-to-one matching rather than maximum-cardinality bipartite matching so a
// strong match (e.g. 0.92) is never sacrificed to force two borderline matches
// near the threshold (e.g. 0.73 + 0.73). Revisit only if real meetings show
// frequent 3+ very similar voices within one 10m window.
func MatchWindowSpeakers(samples []WindowSpeakerEmbedding, threshold float64) map[string]string {
	if len(samples) < 2 {
		return nil
	}
	if threshold <= 0 || threshold > 1 || math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		threshold = DefaultWindowStitchThreshold
	}

	dedup := make(map[string]WindowSpeakerEmbedding, len(samples))
	for _, s := range samples {
		lbl := strings.TrimSpace(s.Label)
		if lbl == "" || s.WindowIndex < 0 || s.SpeechMs < voiceprint.MinUsableSpeechMs || len(s.Vector) == 0 {
			continue
		}
		norm, err := voiceprint.NormalizeL2(s.Vector)
		if err != nil {
			continue
		}
		s.Label = lbl
		s.Vector = norm
		if prev, exists := dedup[lbl]; exists {
			if prev.SpeechMs > s.SpeechMs || (prev.SpeechMs == s.SpeechMs && prev.QualityScore >= s.QualityScore) {
				continue
			}
		}
		dedup[lbl] = s
	}

	byWindow := make(map[int][]WindowSpeakerEmbedding)
	for _, s := range dedup {
		byWindow[s.WindowIndex] = append(byWindow[s.WindowIndex], s)
	}
	if len(byWindow) < 2 {
		return nil
	}

	windowIndices := make([]int, 0, len(byWindow))
	for wi := range byWindow {
		windowIndices = append(windowIndices, wi)
		slices.SortFunc(byWindow[wi], func(a, b WindowSpeakerEmbedding) int {
			return cmp.Compare(a.Label, b.Label)
		})
	}
	slices.Sort(windowIndices)

	type stitchGroup struct {
		canonicalLabel  string
		seedVec         []float32
		sumVec          []float64
		centroid        []float32
		occupiedWindows map[int]bool
	}
	newGroup := func(s WindowSpeakerEmbedding) *stitchGroup {
		sumVec := make([]float64, len(s.Vector))
		for i, v := range s.Vector {
			sumVec[i] = float64(v)
		}
		return &stitchGroup{
			canonicalLabel:  s.Label,
			seedVec:         s.Vector,
			sumVec:          sumVec,
			centroid:        slices.Clone(s.Vector),
			occupiedWindows: map[int]bool{s.WindowIndex: true},
		}
	}
	addToGroup := func(g *stitchGroup, s WindowSpeakerEmbedding) {
		g.occupiedWindows[s.WindowIndex] = true
		for i, v := range s.Vector {
			g.sumVec[i] += float64(v)
		}
		var sumSq float64
		for _, v := range g.sumVec {
			sumSq += v * v
		}
		if sumSq > 0 && !math.IsNaN(sumSq) && !math.IsInf(sumSq, 0) {
			inv := 1.0 / math.Sqrt(sumSq)
			cent := make([]float32, len(g.sumVec))
			for i, v := range g.sumVec {
				cent[i] = float32(v * inv)
			}
			g.centroid = cent
		}
	}

	type candidatePair struct {
		speakerIdx int
		groupIdx   int
		score      float64
		seedSim    float64
		spkLabel   string
		grpLabel   string
	}

	var (
		groups []*stitchGroup
		remap  = make(map[string]string)
	)
	for _, s := range byWindow[windowIndices[0]] {
		groups = append(groups, newGroup(s))
	}

	for _, winIdx := range windowIndices[1:] {
		winSpeakers := byWindow[winIdx]
		var candidates []candidatePair
		for si, spk := range winSpeakers {
			for gi, g := range groups {
				if g.occupiedWindows[winIdx] || len(spk.Vector) != len(g.centroid) {
					continue
				}
				seedSim := voiceprint.CosineSimilarity(spk.Vector, g.seedVec)
				if seedSim < threshold {
					continue
				}
				centSim := voiceprint.CosineSimilarity(spk.Vector, g.centroid)
				if centSim < threshold {
					continue
				}
				candidates = append(candidates, candidatePair{
					speakerIdx: si,
					groupIdx:   gi,
					score:      0.5 * (seedSim + centSim),
					seedSim:    seedSim,
					spkLabel:   spk.Label,
					grpLabel:   g.canonicalLabel,
				})
			}
		}

		slices.SortFunc(candidates, func(a, b candidatePair) int {
			if c := cmp.Compare(b.score, a.score); c != 0 {
				return c
			}
			if c := cmp.Compare(b.seedSim, a.seedSim); c != 0 {
				return c
			}
			if c := cmp.Compare(a.spkLabel, b.spkLabel); c != 0 {
				return c
			}
			return cmp.Compare(a.grpLabel, b.grpLabel)
		})

		matchedSpeaker := make([]bool, len(winSpeakers))
		matchedGroup := make([]bool, len(groups))
		for _, cand := range candidates {
			if matchedSpeaker[cand.speakerIdx] || matchedGroup[cand.groupIdx] {
				continue
			}
			matchedSpeaker[cand.speakerIdx] = true
			matchedGroup[cand.groupIdx] = true
			spk := winSpeakers[cand.speakerIdx]
			g := groups[cand.groupIdx]
			remap[spk.Label] = g.canonicalLabel
			addToGroup(g, spk)
		}

		for si, spk := range winSpeakers {
			if !matchedSpeaker[si] {
				groups = append(groups, newGroup(spk))
			}
		}
	}

	if len(remap) == 0 {
		return nil
	}
	return remap
}

// ApplyWindowSpeakerStitch rewrites segment and word speaker labels according to
// remap while preserving all timestamps, text, and confidence values unchanged.
func ApplyWindowSpeakerStitch(segs []provider.ASRSegment, remap map[string]string) []provider.ASRSegment {
	if len(segs) == 0 || len(remap) == 0 {
		return segs
	}
	out := make([]provider.ASRSegment, len(segs))
	for i, seg := range segs {
		if mapped, ok := remap[strings.TrimSpace(seg.Speaker)]; ok {
			seg.Speaker = mapped
		}
		if len(seg.Words) > 0 {
			var wordsCopy []provider.ASRWord
			for wi, w := range seg.Words {
				if mapped, ok := remap[strings.TrimSpace(w.Speaker)]; ok {
					if wordsCopy == nil {
						wordsCopy = slices.Clone(seg.Words)
					}
					wordsCopy[wi].Speaker = mapped
				}
			}
			if wordsCopy != nil {
				seg.Words = wordsCopy
			}
		}
		out[i] = seg
	}
	return out
}

// stitchMultiWindowSpeakers runs best-effort same-session cross-window voiceprint
// stitching when multi-window ASR produced w{i}_* labels across >=2 windows and
// local voiceprint extraction is available. Any extraction failure, timeout, or
// insufficient-speech condition degrades gracefully and preserves the original labels.
func (w *Worker) stitchMultiWindowSpeakers(
	ctx context.Context,
	rt *workerRuntime,
	sess db.Session,
	asset db.AudioAsset,
	channel string,
	offsetMs int64,
	segs []provider.ASRSegment,
) []provider.ASRSegment {
	if len(segs) == 0 || rt == nil || !rt.voiceprintReady() {
		return segs
	}
	vpModelID := rt.effectiveVoiceprintModelID()
	if vpModelID == "" {
		return segs
	}

	windowByLabel := make(map[string]int)
	windowsSeen := make(map[int]struct{})
	var targetLabels []string
	for _, seg := range segs {
		lbl := strings.TrimSpace(seg.Speaker)
		if lbl == "" {
			continue
		}
		if _, exists := windowByLabel[lbl]; exists {
			continue
		}
		winIdx, _, ok := parseWindowSpeakerLabel(lbl)
		if !ok {
			continue
		}
		windowByLabel[lbl] = winIdx
		windowsSeen[winIdx] = struct{}{}
		targetLabels = append(targetLabels, lbl)
	}
	if len(windowsSeen) < 2 {
		return segs
	}

	dbSegs := make([]db.TranscriptSegment, 0, len(segs))
	for _, seg := range segs {
		lbl := strings.TrimSpace(seg.Speaker)
		if lbl == "" || strings.TrimSpace(seg.Text) == "" {
			continue
		}
		startMs := max(int64(0), seg.StartMs) + offsetMs
		endMs := max(startMs, max(int64(0), seg.EndMs)+offsetMs)
		wordsJSON := encodeASRWordsJSON(seg.Words)
		if offsetMs != 0 && wordsJSON != "" {
			wordsJSON = shiftWordsJSON(wordsJSON, offsetMs)
		}
		dbSegs = append(dbSegs, db.TranscriptSegment{
			SessionID:    sess.ID,
			AssetID:      asset.ID,
			SpeakerLabel: lbl,
			Channel:      channel,
			StartMs:      startMs,
			EndMs:        endMs,
			Text:         seg.Text,
			WordsJSON:    wordsJSON,
		})
	}
	if len(dbSegs) == 0 {
		return segs
	}

	stitchCtx, cancel := context.WithTimeout(ctx, rt.voiceprint.Timeout)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "heard-vp-stitch-*")
	if err != nil {
		w.logger.Warn("cross-window speaker stitch degraded: create temp dir failed",
			"session_id", sess.ID,
			"asset_id", asset.ID,
			"err", err,
		)
		return segs
	}
	defer os.RemoveAll(tmpDir)

	prepared, err := voiceprint.ExtractSpeakerSlices(
		stitchCtx, w.ffmpegBin, w.dataDir, sess, []db.AudioAsset{asset}, dbSegs, targetLabels, tmpDir,
	)
	if err != nil {
		w.logger.Warn("cross-window speaker stitch degraded: slice extraction failed",
			"session_id", sess.ID,
			"asset_id", asset.ID,
			"err", err,
		)
		return segs
	}
	if len(prepared) < 2 {
		return segs
	}

	preparedWindows := make(map[int]struct{})
	sliceInputs := make([]voiceprint.SliceInput, len(prepared))
	prepByLabel := make(map[string]voiceprint.PreparedSlice, len(prepared))
	for i, p := range prepared {
		if winIdx, ok := windowByLabel[p.SpeakerLabel]; ok {
			preparedWindows[winIdx] = struct{}{}
		}
		sliceInputs[i] = voiceprint.SliceInput{
			SpeakerLabel: p.SpeakerLabel,
			AudioPath:    p.AudioPath,
			SourceType:   p.SourceType,
		}
		prepByLabel[p.SpeakerLabel] = p
	}
	if len(preparedWindows) < 2 {
		return segs
	}

	resp, err := rt.voiceprint.Extractor.Extract(stitchCtx, sliceInputs)
	if err != nil {
		w.logger.Warn("cross-window speaker stitch degraded: voiceprint extract failed",
			"session_id", sess.ID,
			"asset_id", asset.ID,
			"err", err,
		)
		return segs
	}
	if err := validateExtractResponse(resp, vpModelID, prepByLabel); err != nil {
		w.logger.Warn("cross-window speaker stitch degraded: invalid extractor response",
			"session_id", sess.ID,
			"asset_id", asset.ID,
			"err", err,
		)
		return segs
	}

	embeds := make([]WindowSpeakerEmbedding, 0, len(resp.Results))
	for _, r := range resp.Results {
		if r.Status != voiceprint.StatusOK || r.SpeechMs < voiceprint.MinUsableSpeechMs || len(r.Vector) == 0 {
			continue
		}
		winIdx, ok := windowByLabel[r.SpeakerLabel]
		if !ok {
			continue
		}
		embeds = append(embeds, WindowSpeakerEmbedding{
			Label:        r.SpeakerLabel,
			WindowIndex:  winIdx,
			Vector:       r.Vector,
			SpeechMs:     r.SpeechMs,
			QualityScore: r.QualityScore,
		})
	}

	threshold := rt.voiceprint.Thresholds.HighThreshold
	if threshold <= 0 {
		threshold = DefaultWindowStitchThreshold
	}
	remap := MatchWindowSpeakers(embeds, threshold)
	if len(remap) == 0 {
		return segs
	}

	w.logger.Info("stitched multi-window speakers via voiceprint",
		"session_id", sess.ID,
		"asset_id", asset.ID,
		"channel", channel,
		"merged_labels", len(remap),
		"threshold", threshold,
	)
	return ApplyWindowSpeakerStitch(segs, remap)
}
