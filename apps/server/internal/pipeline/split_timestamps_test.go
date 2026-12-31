package pipeline

import (
	json "encoding/json/v2"
	"errors"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func mustWordsJSON(t *testing.T, words []provider.ASRWord) string {
	t.Helper()
	b, err := json.Marshal(words)
	if err != nil {
		t.Fatalf("marshal words: %v", err)
	}
	return string(b)
}

func assertTimingInvariant(t *testing.T, raw db.TranscriptSegment, timings []SplitPartTiming, wantK int) {
	t.Helper()
	if len(timings) != wantK {
		t.Fatalf("len(timings) = %d, want %d", len(timings), wantK)
	}
	prevEnd := raw.StartMs
	for i, tm := range timings {
		if tm.StartMs < prevEnd {
			t.Fatalf("part %d start %d < prevEnd %d (all=%+v)", i, tm.StartMs, prevEnd, timings)
		}
		if tm.EndMs <= tm.StartMs {
			t.Fatalf("part %d non-positive duration [%d, %d] (all=%+v)", i, tm.StartMs, tm.EndMs, timings)
		}
		if tm.EndMs > raw.EndMs {
			t.Fatalf("part %d end %d > raw.EndMs %d (all=%+v)", i, tm.EndMs, raw.EndMs, timings)
		}
		prevEnd = tm.EndMs
	}
}

func TestSplitSegmentTimestampsWordAlignedPauseAndRetention(t *testing.T) {
	words := []provider.ASRWord{
		{Text: "我们", StartMs: 1050, EndMs: 1400, Confidence: 0.95},
		{Text: "先", StartMs: 1420, EndMs: 1600, Confidence: 0.94},
		{Text: "看", StartMs: 1620, EndMs: 1850, Confidence: 0.96},
		{Text: "架构", StartMs: 1870, EndMs: 2300, Confidence: 0.93},
		// 700ms inter-speaker silence pause between 2300ms and 3000ms!
		{Text: "好的", StartMs: 3000, EndMs: 3400, Confidence: 0.97},
		{Text: "没", StartMs: 3420, EndMs: 3650, Confidence: 0.95},
		{Text: "问题", StartMs: 3670, EndMs: 4200, Confidence: 0.96},
	}
	raw := db.TranscriptSegment{
		StartMs:   1000,
		EndMs:     4500,
		Text:      "我们先看架构，好的没问题。",
		WordsJSON: mustWordsJSON(t, words),
	}

	// Part 0 keeps normalized text identical -> retains subset words_json.
	// Part 1 rewrites text -> clears subset words_json while keeping exact word-aligned timestamps.
	parts := []SplitPartInput{
		{Text: "我们先看架构，", SplitAnchor: "先看架构"},
		{Text: "好嘞，完全没问题！"},
	}
	out, err := SplitSegmentTimestamps(raw, parts)
	if err != nil {
		t.Fatalf("SplitSegmentTimestamps: %v", err)
	}
	assertTimingInvariant(t, raw, out, 2)

	if !out[0].WordAligned || !out[1].WordAligned {
		t.Fatalf("expected word-aligned split, got %+v", out)
	}
	// Pause [2300, 3000] MUST be preserved!
	if out[0].StartMs != 1050 || out[0].EndMs != 2300 {
		t.Fatalf("part[0] timing = [%d, %d], want [1050, 2300]", out[0].StartMs, out[0].EndMs)
	}
	if out[1].StartMs != 3000 || out[1].EndMs != 4200 {
		t.Fatalf("part[1] timing = [%d, %d], want [3000, 4200]", out[1].StartMs, out[1].EndMs)
	}
	if out[0].WordsJSON == "" {
		t.Fatal("part[0] normalized text matched raw words -> expected subset words_json to be retained")
	}
	var subWords []provider.ASRWord
	if err := json.Unmarshal([]byte(out[0].WordsJSON), &subWords); err != nil || len(subWords) != 4 {
		t.Fatalf("part[0] subset words_json invalid: %q (err=%v)", out[0].WordsJSON, err)
	}
	if out[1].WordsJSON != "" {
		t.Fatalf("part[1] was rewritten -> expected empty words_json, got %q", out[1].WordsJSON)
	}
}

func TestSplitSegmentTimestampsRepeatedAnchorDisambiguation(t *testing.T) {
	// "好的" repeats 3 times; expected character ratio must disambiguate the right hit.
	words := []provider.ASRWord{
		{Text: "好的", StartMs: 100, EndMs: 400},
		{Text: "我", StartMs: 450, EndMs: 600},
		{Text: "知道", StartMs: 650, EndMs: 1000},
		{Text: "好的", StartMs: 1500, EndMs: 1900},
		{Text: "没", StartMs: 2500, EndMs: 2700},
		{Text: "问题", StartMs: 2750, EndMs: 3200},
		{Text: "好的", StartMs: 3800, EndMs: 4200},
	}
	raw := db.TranscriptSegment{
		StartMs:   0,
		EndMs:     4500,
		Text:      "好的我知道好的没问题好的",
		WordsJSON: mustWordsJSON(t, words),
	}

	// Split after the SECOND "好的" (7 runes vs 5 runes -> ratio 7/12 = 0.583).
	out, err := SplitSegmentTimestamps(raw, []SplitPartInput{
		{Text: "好的我知道好的", SplitAnchor: "好的"},
		{Text: "没问题好的"},
	})
	if err != nil {
		t.Fatalf("SplitSegmentTimestamps: %v", err)
	}
	assertTimingInvariant(t, raw, out, 2)
	if !out[0].WordAligned || out[0].EndMs != 1900 || out[1].StartMs != 2500 {
		t.Fatalf("expected split at second '好的' (1900 | 2500), got %+v", out)
	}
}

func TestSplitSegmentTimestampsLocalTypoFuzzyAnchorAndMixedCJK(t *testing.T) {
	words := []provider.ASRWord{
		{Text: "今天", StartMs: 100, EndMs: 500},
		{Text: "测试", StartMs: 550, EndMs: 900},
		{Text: "飞数", StartMs: 950, EndMs: 1400},
		{Text: "妙计", StartMs: 1450, EndMs: 1900},
		{Text: "OK", StartMs: 2500, EndMs: 2900},
		{Text: "got", StartMs: 2950, EndMs: 3200},
		{Text: "it", StartMs: 3250, EndMs: 3500},
	}
	raw := db.TranscriptSegment{
		StartMs:   0,
		EndMs:     4000,
		Text:      "今天测试飞数妙计 OK got it",
		WordsJSON: mustWordsJSON(t, words),
	}

	// Anchor has minor ASR correction ("测试飞书妙计" vs raw "测试飞数妙计", 1-rune diff over 6 runes).
	out, err := SplitSegmentTimestamps(raw, []SplitPartInput{
		{Text: "今天测试飞书妙记", SplitAnchor: "测试飞书妙计"},
		{Text: "OK got it!"},
	})
	if err != nil {
		t.Fatalf("SplitSegmentTimestamps: %v", err)
	}
	assertTimingInvariant(t, raw, out, 2)
	if !out[0].WordAligned || out[0].EndMs != 1900 || out[1].StartMs != 2500 {
		t.Fatalf("fuzzy anchor failed to snap to 1900 | 2500: %+v", out)
	}
	// Part 0 text changed ("飞书妙记" != "飞数妙计") -> WordsJSON cleared; Part 1 normalized text matches "okgotit" -> retained!
	if out[0].WordsJSON != "" {
		t.Fatalf("expected part[0] words_json cleared after typo fix, got %q", out[0].WordsJSON)
	}
	if out[1].WordsJSON == "" {
		t.Fatal("expected part[1] words_json retained for matching mixed English text")
	}
}

func TestSplitSegmentTimestampsNoAnchorAdjacentAlignment(t *testing.T) {
	words := []provider.ASRWord{
		{Text: "我", StartMs: 0, EndMs: 200},
		{Text: "先", StartMs: 200, EndMs: 400},
		{Text: "说", StartMs: 400, EndMs: 600},
		{Text: "，", StartMs: 600, EndMs: 650},
		{Text: "你", StartMs: 1100, EndMs: 1300},
		{Text: "再", StartMs: 1300, EndMs: 1500},
		{Text: "补", StartMs: 1500, EndMs: 1800},
		{Text: "充", StartMs: 1800, EndMs: 2100},
	}
	raw := db.TranscriptSegment{
		StartMs:   0,
		EndMs:     2200,
		Text:      "我先说，你再补充",
		WordsJSON: mustWordsJSON(t, words),
	}

	out, err := SplitSegmentTimestamps(raw, []SplitPartInput{
		{Text: "我先说，"},
		{Text: "你再补充"},
	})
	if err != nil {
		t.Fatalf("SplitSegmentTimestamps: %v", err)
	}
	assertTimingInvariant(t, raw, out, 2)
	if !out[0].WordAligned || !out[1].WordAligned {
		t.Fatalf("expected word-aligned split without anchor, got %+v", out)
	}
	// Trailing comma attaches to part 0, preserving pause [650, 1100].
	if out[0].EndMs != 650 || out[1].StartMs != 1100 {
		t.Fatalf("expected pause [650, 1100], got %+v", out)
	}
	if out[0].WordsJSON == "" || out[1].WordsJSON == "" {
		t.Fatalf("expected both unmodified parts to retain words_json: %+v", out)
	}
}

func TestSplitSegmentTimestampsPartialFailureWholeFallback(t *testing.T) {
	words := []provider.ASRWord{
		{Text: "第一", StartMs: 0, EndMs: 1000},
		{Text: "段话", StartMs: 1000, EndMs: 2000},
		{Text: "第二", StartMs: 2500, EndMs: 3500},
		{Text: "段话", StartMs: 3500, EndMs: 4500},
		{Text: "第三", StartMs: 5000, EndMs: 6000},
		{Text: "段话", StartMs: 6000, EndMs: 7000},
	}
	raw := db.TranscriptSegment{
		StartMs:   0,
		EndMs:     9000,
		Text:      "第一段话第二段话第三段话",
		WordsJSON: mustWordsJSON(t, words),
	}

	// Cut 0 matches cleanly, cut 1 has an unmatchable bogus anchor -> ENTIRE segment must fall back to proportional split.
	out, err := SplitSegmentTimestamps(raw, []SplitPartInput{
		{Text: "第一段话", SplitAnchor: "第一段话"},
		{Text: "第二段话", SplitAnchor: "完全不存在的火星锚点"},
		{Text: "第三段话"},
	})
	if err != nil {
		t.Fatalf("SplitSegmentTimestamps: %v", err)
	}
	assertTimingInvariant(t, raw, out, 3)
	for i, tm := range out {
		if tm.WordAligned || tm.WordsJSON != "" {
			t.Fatalf("part %d must be proportional fallback with empty words_json, got %+v", i, tm)
		}
	}
	// Equal effective weights (4, 4, 4) across [0, 9000] -> [0, 3000], [3000, 6000], [6000, 9000].
	if out[0].StartMs != 0 || out[0].EndMs != 3000 || out[1].StartMs != 3000 || out[1].EndMs != 6000 || out[2].StartMs != 6000 || out[2].EndMs != 9000 {
		t.Fatalf("unexpected proportional fallback timings: %+v", out)
	}
}

func TestSplitSegmentTimestampsValidationAndEdgeCases(t *testing.T) {
	var valErr *db.ValidationError

	// Less than 2 parts.
	if _, err := SplitSegmentTimestamps(db.TranscriptSegment{StartMs: 0, EndMs: 1000}, []SplitPartInput{{Text: "a"}}); !errors.As(err, &valErr) {
		t.Fatalf("len(parts)<2 err = %v, want *db.ValidationError", err)
	}

	// Negative StartMs.
	if _, err := SplitSegmentTimestamps(db.TranscriptSegment{StartMs: -5, EndMs: 1000}, []SplitPartInput{{Text: "a"}, {Text: "b"}}); !errors.As(err, &valErr) {
		t.Fatalf("StartMs<0 err = %v, want *db.ValidationError", err)
	}

	// Duration < K (2ms for 3 parts).
	if _, err := SplitSegmentTimestamps(db.TranscriptSegment{StartMs: 100, EndMs: 102}, []SplitPartInput{
		{Text: "甲"}, {Text: "乙"}, {Text: "丙"},
	}); !errors.As(err, &valErr) {
		t.Fatalf("EndMs-StartMs < K err = %v, want *db.ValidationError", err)
	}

	// Exact minimum duration (EndMs - StartMs == K): 3ms for 3 parts with wildly skewed weights + pure punctuation.
	rawMin := db.TranscriptSegment{StartMs: 500, EndMs: 503, Text: "。。。"}
	outMin, err := SplitSegmentTimestamps(rawMin, []SplitPartInput{
		{Text: "非常长的一段话用来测试权重极度偏斜"},
		{Text: "，。？！"},
		{Text: "..."},
	})
	if err != nil {
		t.Fatalf("exact minimum duration failed: %v", err)
	}
	assertTimingInvariant(t, rawMin, outMin, 3)
	if outMin[0].StartMs != 500 || outMin[0].EndMs != 501 ||
		outMin[1].StartMs != 501 || outMin[1].EndMs != 502 ||
		outMin[2].StartMs != 502 || outMin[2].EndMs != 503 {
		t.Fatalf("exact minimum duration timings = %+v, want [500,501],[501,502],[502,503]", outMin)
	}

	// Pure-punctuation parts with no words_json get equal floor weight 1 each.
	rawPunct := db.TranscriptSegment{StartMs: 1000, EndMs: 2000, Text: "……！？"}
	outPunct, err := SplitSegmentTimestamps(rawPunct, []SplitPartInput{
		{Text: "……"},
		{Text: "！？"},
	})
	if err != nil {
		t.Fatalf("pure punctuation split failed: %v", err)
	}
	assertTimingInvariant(t, rawPunct, outPunct, 2)
	if outPunct[0].StartMs != 1000 || outPunct[0].EndMs != 1500 || outPunct[1].StartMs != 1500 || outPunct[1].EndMs != 2000 {
		t.Fatalf("pure punctuation timings = %+v, want [1000,1500],[1500,2000]", outPunct)
	}

	// Corrupt words_json and overlapping words_json fall back safely to proportional split.
	for _, badWords := range []string{
		`{not json`,
		mustWordsJSON(t, []provider.ASRWord{
			{Text: "前半", StartMs: 1000, EndMs: 2500},
			{Text: "后半", StartMs: 2000, EndMs: 3000}, // overlaps previous word at split boundary!
		}),
	} {
		rawBad := db.TranscriptSegment{StartMs: 1000, EndMs: 3000, Text: "前半后半", WordsJSON: badWords}
		outBad, err := SplitSegmentTimestamps(rawBad, []SplitPartInput{
			{Text: "前半", SplitAnchor: "前半"},
			{Text: "后半"},
		})
		if err != nil {
			t.Fatalf("bad words_json %q returned err: %v", badWords, err)
		}
		assertTimingInvariant(t, rawBad, outBad, 2)
		if outBad[0].WordAligned || outBad[1].WordAligned {
			t.Fatalf("expected proportional fallback for bad/overlapping words %q, got %+v", badWords, outBad)
		}
	}
}

func TestSplitSegmentTimestampsMidTokenCutFallsBackProportionally(t *testing.T) {
	// Phrase token "第一句。第二句" spans across the intended split point (1000..8000ms).
	// Snapping to the token edge would push part 1 to 9000..9500ms, missing its speech!
	// Both anchored and unanchored splits MUST fall back to proportional splitting.
	words := []provider.ASRWord{
		{Text: "开场", StartMs: 100, EndMs: 500},
		{Text: "第一句。第二句", StartMs: 1000, EndMs: 8000},
		{Text: "结束", StartMs: 9000, EndMs: 9500},
	}
	raw := db.TranscriptSegment{
		StartMs:   0,
		EndMs:     10000,
		Text:      "开场第一句。第二句结束",
		WordsJSON: mustWordsJSON(t, words),
	}

	for _, tc := range []struct {
		name   string
		anchor string
	}{
		{name: "with_mid_token_anchor", anchor: "第一句。"},
		{name: "without_anchor", anchor: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := SplitSegmentTimestamps(raw, []SplitPartInput{
				{Text: "开场第一句。", SplitAnchor: tc.anchor},
				{Text: "第二句结束"},
			})
			if err != nil {
				t.Fatalf("SplitSegmentTimestamps: %v", err)
			}
			assertTimingInvariant(t, raw, out, 2)
			if out[0].WordAligned || out[1].WordAligned || out[0].WordsJSON != "" || out[1].WordsJSON != "" {
				t.Fatalf("mid-token cut must fall back to proportional split, got %+v", out)
			}
			// Equal effective rune counts (5 vs 5) -> [0, 5000] and [5000, 10000].
			if out[0].StartMs != 0 || out[0].EndMs != 5000 || out[1].StartMs != 5000 || out[1].EndMs != 10000 {
				t.Fatalf("expected proportional [0,5000]/[5000,10000], got %+v", out)
			}
		})
	}

	// Contrast: trailing punctuation inside a token ("第一句。") when the split IS at the
	// normalized token boundary MUST still align cleanly via Tier 2 normalized match.
	punctTokenWords := []provider.ASRWord{
		{Text: "第一句。", StartMs: 100, EndMs: 4000},
		{Text: "第二句", StartMs: 5000, EndMs: 9000},
	}
	rawPunctToken := db.TranscriptSegment{
		StartMs:   0,
		EndMs:     10000,
		Text:      "第一句。第二句",
		WordsJSON: mustWordsJSON(t, punctTokenWords),
	}
	outPunct, err := SplitSegmentTimestamps(rawPunctToken, []SplitPartInput{
		{Text: "第一句。", SplitAnchor: "第一句"},
		{Text: "第二句"},
	})
	if err != nil {
		t.Fatalf("SplitSegmentTimestamps punct-token boundary: %v", err)
	}
	assertTimingInvariant(t, rawPunctToken, outPunct, 2)
	if !outPunct[0].WordAligned || !outPunct[1].WordAligned || outPunct[0].EndMs != 4000 || outPunct[1].StartMs != 5000 {
		t.Fatalf("expected exact normalized word boundary [100,4000]/[5000,9000], got %+v", outPunct)
	}
}
