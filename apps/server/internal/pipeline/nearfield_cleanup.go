package pipeline

import (
	"cmp"
	"context"
	json "encoding/json/v2"
	"os/exec"
	"slices"
	"strings"
	"unicode"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

const (
	// Alignment tolerance applied when matching ASR segment timestamps against
	// slice-derived ActiveSpans or explicit near-field keep windows.
	postASRActiveSpanToleranceMs       int64 = 1000
	postASRNearfieldWindowToleranceMs  int64 = 500
	trivialFillerMaxMeaningfulRunes          = 4
	trivialEnglishFillerMaxLetterRunes       = 10
)

// FilterASRSegmentsByKeepWindows retains ASR segments whose [StartMs, EndMs] interval
// overlaps at least one keep window expanded by +/- toleranceMs. Preserves original
// segment order and timestamps (never mutates the continuous audio timeline).
func FilterASRSegmentsByKeepWindows(segs []provider.ASRSegment, keep []SpeechSegment, toleranceMs int64) []provider.ASRSegment {
	if len(segs) == 0 || len(keep) == 0 {
		return nil
	}
	tol := max(int64(0), toleranceMs)
	normalized := make([]SpeechSegment, 0, len(keep))
	for _, w := range keep {
		if w.EndMs <= w.StartMs {
			continue
		}
		normalized = append(normalized, SpeechSegment{
			StartMs: max(int64(0), w.StartMs-tol),
			EndMs:   w.EndMs + tol,
		})
	}
	if len(normalized) == 0 {
		return nil
	}
	slices.SortFunc(normalized, func(a, b SpeechSegment) int {
		if c := cmp.Compare(a.StartMs, b.StartMs); c != 0 {
			return c
		}
		return cmp.Compare(a.EndMs, b.EndMs)
	})
	merged := make([]SpeechSegment, 0, len(normalized))
	for _, w := range normalized {
		if len(merged) == 0 || w.StartMs > merged[len(merged)-1].EndMs {
			merged = append(merged, w)
		} else if w.EndMs > merged[len(merged)-1].EndMs {
			merged[len(merged)-1].EndMs = w.EndMs
		}
	}

	out := make([]provider.ASRSegment, 0, len(segs))
	for _, seg := range segs {
		s := max(int64(0), seg.StartMs)
		e := max(s, seg.EndMs)
		if overlapsAnySpan(s, e, merged) {
			out = append(out, seg)
		}
	}
	return out
}

func overlapsAnySpan(startMs, endMs int64, sortedMerged []SpeechSegment) bool {
	// Binary search for the first window whose EndMs >= startMs.
	idx, _ := slices.BinarySearchFunc(sortedMerged, startMs, func(w SpeechSegment, target int64) int {
		if w.EndMs < target {
			return -1
		}
		return 1
	})
	if idx < len(sortedMerged) && sortedMerged[idx].StartMs <= endMs && sortedMerged[idx].EndMs >= startMs {
		return true
	}
	return false
}

type nearfieldActiveSpansEnvelope struct {
	Nearfield bool            `json:"nearfield"`
	Spans     []SpeechSegment `json:"spans"`
}

// encodeSliceActiveSpansJSON serializes slice-time active speech spans. Only when
// Silero near-field filtering actually ran during slice (nearfieldVerified=true) is
// the payload wrapped with `"nearfield":true` so post-ASR filtering never mistakes
// plain/FFmpeg-fallback spans for a near-field mask.
func encodeSliceActiveSpansJSON(spans []SpeechSegment, nearfieldVerified bool) (string, error) {
	if len(spans) == 0 {
		return "", nil
	}
	if nearfieldVerified {
		b, err := json.Marshal(nearfieldActiveSpansEnvelope{
			Nearfield: true,
			Spans:     spans,
		})
		if err != nil {
			return "", err
		}
		return string(b), nil
	}
	b, err := json.Marshal(spans)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func parseEpisodeLocalKeepSpans(activeSpansJSON string, sourceOffsetMs, clipDurMs int64) ([]SpeechSegment, bool) {
	trimmed := strings.TrimSpace(activeSpansJSON)
	if trimmed == "" || trimmed[0] != '{' {
		return nil, false
	}
	var env nearfieldActiveSpansEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil || !env.Nearfield || len(env.Spans) == 0 {
		return nil, false
	}
	baseOffset := max(int64(0), sourceOffsetMs)
	out := make([]SpeechSegment, 0, len(env.Spans))
	for _, sp := range env.Spans {
		s := max(int64(0), sp.StartMs-baseOffset)
		e := sp.EndMs - baseOffset
		if clipDurMs > 0 {
			e = min(e, clipDurMs)
		}
		if e > s {
			out = append(out, SpeechSegment{StartMs: s, EndMs: e})
		}
	}
	return out, len(out) > 0
}

// filterSingleTrackNearfield performs server-side post-ASR near-field segment filtering
// uniformly across all ASR backends (local_infer, seed_asr, openai_compat, deepgram).
//
// Strategy:
//  1. For sliced episodes carrying active_spans_json from slice-time SileroCLIVAD
//     --nearfield-filter, reuse those near-field spans directly (zero extra subprocess).
//  2. Otherwise (e.g. independent short mono recordings that bypassed slice), run local
//     SileroCLIVAD --nearfield-filter (or injected test VADDetector) once on asrPath and
//     filter against nearfield_windows (or returned segments).
//  3. Fail open (keep all ASR segments) if no local Silero detector is available or if
//     local VAD fails with an error, so transient helper errors never drop transcripts.
func (w *Worker) filterSingleTrackNearfield(
	ctx context.Context,
	rt *workerRuntime,
	sess db.Session,
	asset db.AudioAsset,
	asrPath string,
	clipDurMs int64,
	segs []provider.ASRSegment,
) []provider.ASRSegment {
	if len(segs) == 0 {
		return segs
	}

	if asset.RawRecordingID != "" {
		if keepSpans, ok := parseEpisodeLocalKeepSpans(asset.ActiveSpansJSON, asset.SourceOffsetMs, clipDurMs); ok {
			filtered := FilterASRSegmentsByKeepWindows(segs, keepSpans, postASRActiveSpanToleranceMs)
			if len(filtered) != len(segs) {
				w.logger.Info("post-ASR near-field filter dropped off-window segments using slice active spans",
					"session_id", sess.ID,
					"asset_id", asset.ID,
					"source_type", sess.SourceType,
					"kept", len(filtered),
					"dropped", len(segs)-len(filtered),
				)
			}
			return filtered
		}
	}

	detector := w.resolvePostASRNearfieldDetector(rt)
	if detector == nil {
		return segs
	}

	nfCtx := WithVADNearfieldFilter(ctx, true)
	var (
		keepSpans []SpeechSegment
		tolMs     = postASRActiveSpanToleranceMs
		err       error
	)
	if nfDet, ok := detector.(NearfieldVADDetector); ok {
		var res VADResult
		res, err = nfDet.DetectSpeechWithNearfield(nfCtx, asrPath, clipDurMs)
		if err == nil {
			if res.HasNearfieldWindows {
				keepSpans = res.NearfieldWindows
				tolMs = postASRNearfieldWindowToleranceMs
			} else {
				keepSpans = res.Segments
			}
		}
	} else {
		keepSpans, err = detector.DetectSpeech(nfCtx, asrPath, clipDurMs)
	}
	if err != nil {
		w.logger.Warn("post-ASR local near-field VAD failed; keeping unfiltered ASR segments",
			"session_id", sess.ID,
			"asset_id", asset.ID,
			"source_type", sess.SourceType,
			"err", err,
		)
		return segs
	}

	filtered := FilterASRSegmentsByKeepWindows(segs, keepSpans, tolMs)
	if len(filtered) != len(segs) {
		w.logger.Info("post-ASR near-field filter dropped distant background segments",
			"session_id", sess.ID,
			"asset_id", asset.ID,
			"source_type", sess.SourceType,
			"kept", len(filtered),
			"dropped", len(segs)-len(filtered),
		)
	}
	return filtered
}

func (w *Worker) resolvePostASRNearfieldDetector(rt *workerRuntime) VADDetector {
	if w.vadDetector != nil {
		return w.vadDetector
	}
	if rt == nil || rt.vad.Mode == "disabled" || rt.vad.Mode == "ffmpeg" {
		return nil
	}
	if strings.TrimSpace(rt.vad.SileroBin) == "" {
		return nil
	}
	if _, err := exec.LookPath(rt.vad.SileroBin); err != nil {
		return nil
	}
	return &SileroCLIVAD{
		Bin:       rt.vad.SileroBin,
		Model:     rt.vad.SileroModel,
		Threshold: rt.vad.SileroThreshold,
		Threads:   rt.vad.ONNXThreads,
		Nearfield: rt.vad.NearfieldConfig(),
	}
}

var knownNonSpeechPlaceholderTags = map[string]struct{}{
	"environmental sounds":  {},
	"environmental sound":   {},
	"human sounds":          {},
	"human sound":           {},
	"unintelligible speech": {},
	"unintelligible":        {},
	"hard speech":           {},
	"music":                 {},
	"music playing":         {},
	"laughter":              {},
	"laughing":              {},
	"silence":               {},
	"blank_audio":           {},
	"blank audio":           {},
	"no speech":             {},
	"inaudible":             {},
	"applause":              {},
	"noise":                 {},
	"background noise":      {},
	"singing":               {},
	"cough":                 {},
	"coughing":              {},
	"sigh":                  {},
	"sighing":               {},
	"crosstalk":             {},
	"sound":                 {},
	"sounds":                {},
	"audio":                 {},
	"静音":                    {},
	"音乐":                    {},
	"掌声":                    {},
	"笑声":                    {},
	"噪声":                    {},
	"噪音":                    {},
	"背景音":                   {},
	"环境音":                   {},
	"杂音":                    {},
	"无法识别":                  {},
}

func isKnownNonSpeechTag(inner string) bool {
	norm := strings.ToLower(strings.TrimSpace(inner))
	if norm == "" {
		return false
	}
	if _, ok := knownNonSpeechPlaceholderTags[norm]; ok {
		return true
	}
	// Match compound non-speech annotations like "Environmental Sounds / Noise" or "Background Music".
	for _, kw := range []string{
		"environmental sound",
		"human sound",
		"unintelligible",
		"hard speech",
		"blank_audio",
		"blank audio",
		"no speech",
		"background noise",
		"inaudible",
	} {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

// stripKnownNonSpeechPlaceholders removes recognized ASR non-speech markers such as
// `[Environmental Sounds]`, `[Human Sounds]`, `[Unintelligible Speech]`, `[Hard Speech]`,
// `(Music)`, or `（环境音）` while leaving ordinary bracketed text untouched.
func stripKnownNonSpeechPlaceholders(s string) string {
	if s == "" {
		return ""
	}
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(runes); {
		var closeCh rune
		switch runes[i] {
		case '[':
			closeCh = ']'
		case '(':
			closeCh = ')'
		case '（':
			closeCh = '）'
		case '【':
			closeCh = '】'
		}
		if closeCh != 0 {
			end := -1
			for j := i + 1; j < len(runes); j++ {
				if runes[j] == closeCh {
					end = j
					break
				}
				if runes[j] == runes[i] {
					break
				}
			}
			if end > i+1 && isKnownNonSpeechTag(string(runes[i+1:end])) {
				b.WriteByte(' ')
				i = end + 1
				continue
			}
		}
		b.WriteRune(runes[i])
		i++
	}
	return b.String()
}

var pureChineseFillerRunes = map[rune]struct{}{
	'嗯': {}, '啊': {}, '哦': {}, '噢': {}, '呃': {}, '额': {}, '诶': {},
	'唉': {}, '哎': {}, '欸': {}, '呵': {}, '哈': {}, '嘿': {}, '咳': {},
	'喂': {}, '嘛': {}, '呢': {}, '吧': {}, '呀': {}, '哟': {}, '唔': {},
	'哼': {}, '呐': {}, '咦': {},
}

// Conservative backchannel prefix runes allowed with '对' (e.g. "嗯对", "嗯对对", "哦对对").
// Deliberately excludes meaningful response words like "好吧", "行啊", "是吧", "对啊".
var backchannelDuiPrefixRunes = map[rune]struct{}{
	'嗯': {}, '哦': {}, '噢': {}, '呃': {}, '额': {}, '唔': {},
}

var pureEnglishFillerWords = map[string]struct{}{
	"uh": {}, "um": {}, "umm": {}, "uhh": {}, "hm": {}, "hmm": {}, "hmmm": {},
	"mm": {}, "mmm": {}, "ah": {}, "ahh": {}, "oh": {}, "ohh": {}, "eh": {},
	"er": {}, "erm": {}, "huh": {}, "mhm": {}, "ha": {}, "haha": {},
}

// ClassifyEmptyTranscript conservatively classifies whether a session transcript has
// no substantive speech content and should be auto-cleaned before correction/LLM:
//  1. "no_segments": zero segments.
//  2. "placeholder_only": after stripping known non-speech placeholders, whitespace,
//     and punctuation, zero meaningful characters remain.
//  3. "trivial_filler": remaining content is <= 4 meaningful runes consisting solely of
//     pure interjections (e.g. "嗯", "啊", "哦", "呃", "诶"), pure backchannel "对"
//     repetitions/prefixes (e.g. "嗯对对", "对对对"), a 3-4 char single-character
//     stutter repetition (e.g. "我我我"), or pure English non-lexical vocalizations
//     (e.g. "uh", "hmm"). Meaningful short replies ("好吧", "行啊", "是吧", "好的",
//     "你好", "谢谢", "开会了", "正常讨论", "OK", "Hello") are strictly preserved.
func ClassifyEmptyTranscript(segments []db.TranscriptSegment) (bool, string) {
	if len(segments) == 0 {
		return true, "no_segments"
	}

	var (
		meaningfulRunes []rune
		asciiTokens     []string
		hasNonASCII     bool
		curASCII        strings.Builder
	)
	flushASCII := func() {
		if curASCII.Len() > 0 {
			asciiTokens = append(asciiTokens, strings.ToLower(curASCII.String()))
			curASCII.Reset()
		}
	}

	for _, seg := range segments {
		cleaned := stripKnownNonSpeechPlaceholders(seg.EffectiveText())
		for _, r := range cleaned {
			if unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) || unicode.IsControl(r) {
				flushASCII()
				continue
			}
			meaningfulRunes = append(meaningfulRunes, r)
			if r <= 0x7F {
				curASCII.WriteRune(r)
			} else {
				hasNonASCII = true
				flushASCII()
			}
		}
		flushASCII()
	}

	if len(meaningfulRunes) == 0 {
		return true, "placeholder_only"
	}

	if !hasNonASCII && len(asciiTokens) > 0 && len(asciiTokens) <= 3 && len(meaningfulRunes) <= trivialEnglishFillerMaxLetterRunes {
		allEnglishFillers := true
		for _, tok := range asciiTokens {
			if _, ok := pureEnglishFillerWords[tok]; !ok {
				allEnglishFillers = false
				break
			}
		}
		if allEnglishFillers {
			return true, "trivial_filler"
		}
		return false, ""
	}

	if len(meaningfulRunes) > trivialFillerMaxMeaningfulRunes {
		return false, ""
	}

	allFiller := true
	allBackchannelDui := true
	duiCount := 0
	hasDuiPrefix := false
	allSame := true
	firstRune := meaningfulRunes[0]
	for _, r := range meaningfulRunes {
		if r != firstRune {
			allSame = false
		}
		if _, isFiller := pureChineseFillerRunes[r]; !isFiller {
			allFiller = false
		}
		if r == '对' {
			duiCount++
		} else if _, isPrefix := backchannelDuiPrefixRunes[r]; isPrefix {
			hasDuiPrefix = true
		} else {
			allBackchannelDui = false
		}
	}

	// Pure interjections (1..4 runes, e.g. "嗯", "啊", "哦", "呃", "诶", "哈哈").
	if allFiller {
		return true, "trivial_filler"
	}
	// Backchannel "嗯对" / "嗯对对" / "对对" / "对对对" (excludes "好吧", "行啊", "是吧", "对啊").
	if allBackchannelDui && duiCount > 0 && (hasDuiPrefix || duiCount >= 2) {
		return true, "trivial_filler"
	}
	// 3-4 character single-rune stutter/hallucination (e.g. "我我我", "这这这");
	// intentionally requires >= 3 so legitimate 2-char reduplicated words ("谢谢", "爸爸") survive.
	if allSame && len(meaningfulRunes) >= 3 {
		return true, "trivial_filler"
	}
	return false, ""
}

func (w *Worker) tryCleanupEmptySession(
	ctx context.Context,
	job db.Job,
	sess db.Session,
	asset db.AudioAsset,
	reason string,
	requireSingleAsset bool,
	expectedSnapshotHash string,
) (db.EmptySessionCleanupResult, error) {
	res, err := w.store.CleanupEmptySession(
		ctx,
		job.ID,
		job.LeaseToken,
		sess.ID,
		asset.ID,
		requireSingleAsset,
		expectedSnapshotHash,
		w.now(),
	)
	if err != nil {
		return db.EmptySessionCleanupResult{}, err
	}
	if !res.Deleted {
		return res, nil
	}
	w.logger.Info("auto-cleaned empty or trivial-filler session",
		"job_id", job.ID,
		"session_id", sess.ID,
		"asset_id", asset.ID,
		"source_type", sess.SourceType,
		"source_recording_id", res.SourceRecordingID,
		"reason", reason,
		"archive_preserved", true,
		"raw_recording_preserved", res.RawRecordingKept,
		"archived_paths", res.ArchivedPaths,
	)
	return res, nil
}
