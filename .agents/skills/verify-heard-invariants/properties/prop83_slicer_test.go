package voiceprint

import (
	json "encoding/json/v2"
	"math/rand/v2"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func genRandomWordsJSON(rng *rand.Rand, segStart, segEnd int64) string {
	mode := rng.IntN(6)
	switch mode {
	case 0:
		return ""
	case 1:
		return "{bad-json"
	case 2:
		return "[]"
	}
	n := rng.IntN(12) + 1
	words := make([]provider.ASRWord, n)
	for i := range n {
		var ws, we int64
		switch rng.IntN(5) {
		case 0:
			ws = -int64(rng.IntN(2000))
			we = ws + int64(rng.IntN(1500)) - 300
		case 1:
			ws = segStart + int64(rng.IntN(max(1, int(segEnd-segStart))))
			we = ws - int64(rng.IntN(500)+1)
		case 2:
			if rng.IntN(2) == 0 {
				ws = max(int64(0), segStart-int64(rng.IntN(3000)))
				we = segStart + int64(rng.IntN(500))
			} else {
				ws = segEnd - int64(rng.IntN(500))
				we = segEnd + int64(rng.IntN(3000))
			}
		default:
			dur := max(int64(1), segEnd-segStart)
			ws = segStart + int64(rng.IntN(int(dur)))
			we = ws + int64(rng.IntN(1500)+50)
		}
		words[i] = provider.ASRWord{Text: "w", StartMs: ws, EndMs: we}
	}
	b, _ := json.Marshal(words)
	return string(b)
}

// Property 83A: non-overlapping per-speaker segments + cross-speaker overlaps + adversarial words.
func TestProp83SelectCleanSpansNonOverlappingPerSpeaker(t *testing.T) {
	rng := rand.New(rand.NewPCG(8301, 2026))
	speakers := []string{"[我]", "spk_0", "spk_1", "spk_2"}
	channels := []string{"left", "right", "mixed", ""}

	for trial := range 1000 {
		var segs []db.TranscriptSegment
		for si, spk := range speakers {
			ch := channels[si%len(channels)]
			if spk == "[我]" && rng.IntN(2) == 0 {
				ch = "left"
			}
			cur := int64(rng.IntN(5000))
			count := rng.IntN(8) + 1
			for range count {
				gap := int64(rng.IntN(4000))
				dur := int64(rng.IntN(12000) + 100)
				start := cur + gap
				end := start + dur
				cur = end
				segs = append(segs, db.TranscriptSegment{
					AssetID:      "asset-1",
					SpeakerLabel: spk,
					Channel:      ch,
					StartMs:      start,
					EndMs:        end,
					WordsJSON:    genRandomWordsJSON(rng, start, end),
				})
			}
		}
		rng.Shuffle(len(segs), func(i, j int) { segs[i], segs[j] = segs[j], segs[i] })

		res := SelectCleanSpans(segs, nil)
		for lbl, sel := range res {
			var sum int64
			for i, sp := range sel.Spans {
				dur := sp.SessionEndMs - sp.SessionStartMs
				if sp.SessionStartMs < 0 {
					t.Fatalf("trial %d speaker %s span %d negative start: %+v", trial, lbl, i, sp)
				}
				if dur < MinCleanSpanMs {
					t.Fatalf("trial %d speaker %s span %d duration %d < %d: %+v", trial, lbl, i, dur, MinCleanSpanMs, sp)
				}
				if i > 0 && sp.SessionStartMs < sel.Spans[i-1].SessionEndMs {
					t.Fatalf("trial %d speaker %s non-monotonic/overlapping spans: prev=%+v cur=%+v", trial, lbl, sel.Spans[i-1], sp)
				}
				contained := false
				for _, seg := range segs {
					if seg.SpeakerLabel == lbl &&
						sp.SessionStartMs >= seg.StartMs+SpanBoundaryMarginMs &&
						sp.SessionEndMs <= seg.EndMs-SpanBoundaryMarginMs {
						contained = true
						break
					}
				}
				if !contained {
					t.Fatalf("trial %d speaker %s span %+v outside all speaker segments with margin", trial, lbl, sp)
				}
				for _, seg := range segs {
					if seg.SpeakerLabel == lbl || seg.EndMs <= seg.StartMs {
						continue
					}
					if !channelsCanOverlap(sp.Channel, seg.Channel) {
						continue
					}
					if sp.SessionStartMs < seg.EndMs && sp.SessionEndMs > seg.StartMs {
						t.Fatalf("trial %d speaker %s span %+v overlaps other speaker %s [%d..%d]",
							trial, lbl, sp, seg.SpeakerLabel, seg.StartMs, seg.EndMs)
					}
				}
				sum += dur
			}
			if sum != sel.TotalMs {
				t.Fatalf("trial %d speaker %s TotalMs=%d != sum=%d", trial, lbl, sel.TotalMs, sum)
			}
			if sel.TotalMs > TargetSliceMaxMs {
				t.Fatalf("trial %d speaker %s TotalMs=%d > TargetSliceMaxMs=%d", trial, lbl, sel.TotalMs, TargetSliceMaxMs)
			}
		}
	}
}

// Property 83B: overlapping same-speaker segments and negative StartMs must still produce
// non-negative, non-overlapping, strictly monotonic spans with accurate TotalMs (fixed in PR #100).
func TestProp83SelectCleanSpansAdversarialSegments(t *testing.T) {
	rng := rand.New(rand.NewPCG(8302, 2026))
	assets := []string{"a1", "a2"}
	channels := []string{"mixed", "right", ""}

	for trial := range 500 {
		n := rng.IntN(4) + 2
		segs := make([]db.TranscriptSegment, n)
		for i := range n {
			s := int64(rng.IntN(8000)) - 2000
			e := s + int64(rng.IntN(14000)) + 200
			segs[i] = db.TranscriptSegment{
				AssetID:      assets[rng.IntN(len(assets))],
				SpeakerLabel: "spk_0",
				Channel:      channels[rng.IntN(len(channels))],
				StartMs:      s,
				EndMs:        e,
				WordsJSON:    genRandomWordsJSON(rng, max(int64(0), s), max(int64(1), e)),
			}
		}
		res := SelectCleanSpans(segs, nil)
		sel, ok := res["spk_0"]
		if !ok {
			continue
		}
		var sum int64
		for i, sp := range sel.Spans {
			dur := sp.SessionEndMs - sp.SessionStartMs
			if sp.SessionStartMs < 0 {
				t.Fatalf("trial %d negative span start: %+v", trial, sp)
			}
			if dur < MinCleanSpanMs {
				t.Fatalf("trial %d span duration %d < %d: %+v", trial, dur, MinCleanSpanMs, sp)
			}
			if i > 0 && sp.SessionStartMs < sel.Spans[i-1].SessionEndMs {
				t.Fatalf("trial %d overlapping same-speaker spans: prev=%+v cur=%+v", trial, sel.Spans[i-1], sp)
			}
			sum += dur
		}
		if sum != sel.TotalMs {
			t.Fatalf("trial %d TotalMs=%d != sum=%d", trial, sel.TotalMs, sum)
		}
		if sel.TotalMs > TargetSliceMaxMs {
			t.Fatalf("trial %d TotalMs=%d > TargetSliceMaxMs=%d", trial, sel.TotalMs, TargetSliceMaxMs)
		}
	}
}

// Deterministic regression for same-speaker overlapping segments [0..10000] & [2000..14000].
func TestProp83SameSpeakerOverlapMerged(t *testing.T) {
	segs := []db.TranscriptSegment{
		{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 10000},
		{AssetID: "a1", SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2000, EndMs: 14000},
	}
	res := SelectCleanSpans(segs, nil)
	sel, ok := res["spk_0"]
	if !ok {
		t.Fatalf("expected clean selection for spk_0")
	}
	for i := 1; i < len(sel.Spans); i++ {
		if sel.Spans[i].SessionStartMs < sel.Spans[i-1].SessionEndMs {
			t.Fatalf("overlapping spans emitted: %+v", sel.Spans)
		}
	}
	if sel.TotalMs > 14000 {
		t.Fatalf("TotalMs=%d exceeds actual audio union 14000ms: %+v", sel.TotalMs, sel.Spans)
	}
}
