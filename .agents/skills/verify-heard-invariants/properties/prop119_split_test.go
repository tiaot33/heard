package pipeline

import (
	json "encoding/json/v2"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

// Property 119A: SplitSegmentTimestamps strict monotonicity, bounds, uniform fallback,
// subset words_json consistency, validation errors, and input immutability.
func TestProp119SplitSegmentTimestampsInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(11901, 2026))
	vocab := []string{
		"我们", "今天", "先看", "架构", "飞书", "妙记", "好的", "没问题",
		"OK", "API", "v2", "300", "，", "。", "？", "！", "...", "ＡＢＣ",
	}

	// 1. Invalid inputs MUST always return a validation error.
	for trial := range 200 {
		var (
			raw   db.TranscriptSegment
			parts []SplitPartInput
		)
		switch trial % 3 {
		case 0:
			// K < 2
			raw = db.TranscriptSegment{StartMs: 0, EndMs: 5000, Text: "单段"}
			if rng.IntN(2) == 0 {
				parts = nil
			} else {
				parts = []SplitPartInput{{Text: "单段"}}
			}
		case 1:
			// StartMs < 0
			raw = db.TranscriptSegment{StartMs: -int64(rng.IntN(100) + 1), EndMs: 5000, Text: "负起点"}
			parts = []SplitPartInput{{Text: "负"}, {Text: "起点"}}
		case 2:
			// EndMs - StartMs < K
			k := rng.IntN(7) + 2
			start := int64(rng.IntN(10000))
			dur := int64(rng.IntN(k)) // 0 .. k-1
			raw = db.TranscriptSegment{StartMs: start, EndMs: start + dur, Text: "极短"}
			parts = make([]SplitPartInput, k)
			for i := range k {
				parts[i] = SplitPartInput{Text: "字"}
			}
		}
		if out, err := SplitSegmentTimestamps(raw, parts); err == nil {
			t.Fatalf("invalid trial %d: expected error for raw=[%d,%d] K=%d, got out=%+v",
				trial, raw.StartMs, raw.EndMs, len(parts), out)
		}
	}

	// 2. Valid inputs MUST satisfy all mathematical & structural invariants.
	for trial := range 1000 {
		k := rng.IntN(7) + 2 // 2..8 parts
		startMs := int64(rng.IntN(20000))
		var durMs int64
		switch rng.IntN(5) {
		case 0:
			durMs = int64(k) // exact minimum duration
		case 1:
			durMs = int64(k + rng.IntN(10))
		default:
			durMs = int64(k + 50 + rng.IntN(15000))
		}
		endMs := startMs + durMs

		// Generate raw words in one of several regimes: clean monotonic with pauses,
		// overlapping/adversarial, out-of-range, corrupt JSON, or empty.
		var (
			words     []provider.ASRWord
			wordsJSON string
		)
		mode := rng.IntN(6)
		switch mode {
		case 0, 1, 2:
			// Monotonic words with optional pauses.
			nWords := k + rng.IntN(12)
			cur := startMs + int64(rng.IntN(max(1, int(min(durMs/10, 100)))))
			step := max(int64(1), (endMs-cur)/int64(nWords*2+1))
			for wi := range nWords {
				if cur >= endMs {
					break
				}
				wEnd := min(endMs, cur+max(int64(1), int64(rng.IntN(int(step)+1))))
				if wEnd <= cur {
					break
				}
				conf := rng.Float64()*2.0 - 0.5
				if wi == 0 && rng.IntN(5) == 0 {
					conf = math.NaN()
				}
				words = append(words, provider.ASRWord{
					Text:       vocab[rng.IntN(len(vocab))],
					StartMs:    cur,
					EndMs:      wEnd,
					Confidence: conf,
				})
				gap := int64(rng.IntN(int(step) + 1))
				cur = wEnd + gap
			}
			b, _ := json.Marshal(words)
			wordsJSON = string(b)
		case 3:
			// Adversarial overlapping / out-of-range words.
			nWords := k + rng.IntN(6)
			for range nWords {
				ws := startMs - 500 + int64(rng.IntN(int(durMs)+1000))
				we := ws + int64(rng.IntN(500)) - 100
				words = append(words, provider.ASRWord{
					Text:       vocab[rng.IntN(len(vocab))],
					StartMs:    ws,
					EndMs:      we,
					Confidence: rng.Float64()*3.0 - 1.0,
				})
			}
			b, _ := json.Marshal(words)
			wordsJSON = string(b)
		case 4:
			wordsJSON = "{corrupt-json"
		case 5:
			wordsJSON = ""
		}

		// Build parts from slices of generated words (sometimes unmodified, sometimes rewritten,
		// sometimes with exact/typo/bogus/empty anchors).
		parts := make([]SplitPartInput, k)
		var rawTextBuf strings.Builder
		for _, w := range words {
			rawTextBuf.WriteString(w.Text)
		}
		for i := range k {
			var partText string
			if len(words) >= k && rng.IntN(3) != 0 {
				lo := (i * len(words)) / k
				hi := ((i + 1) * len(words)) / k
				if hi <= lo {
					hi = min(len(words), lo+1)
				}
				var sb strings.Builder
				for _, w := range words[lo:hi] {
					sb.WriteString(w.Text)
				}
				partText = sb.String()
				if rng.IntN(4) == 0 {
					partText += "改写后缀"
				}
			} else {
				// Pure punctuation or random vocab.
				nTok := rng.IntN(4) + 1
				var sb strings.Builder
				for range nTok {
					sb.WriteString(vocab[rng.IntN(len(vocab))])
				}
				partText = sb.String()
			}
			anchor := ""
			if i < k-1 {
				switch rng.IntN(4) {
				case 0:
					anchor = partText
				case 1:
					anchor = "不存在的随机火星锚点XYZ"
				case 2:
					anchor = ""
				case 3:
					r := []rune(partText)
					if len(r) > 2 {
						anchor = string(r[len(r)/2:])
					}
				}
			}
			parts[i] = SplitPartInput{Text: partText, SplitAnchor: anchor}
		}

		raw := db.TranscriptSegment{
			ID:        int64(trial + 1),
			StartMs:   startMs,
			EndMs:     endMs,
			Text:      rawTextBuf.String(),
			WordsJSON: wordsJSON,
		}
		rawSnapshot := raw
		partsSnapshot := slices.Clone(parts)

		out, err := SplitSegmentTimestamps(raw, parts)
		if err != nil {
			t.Fatalf("trial %d (mode=%d K=%d [%d,%d]): unexpected error: %v", trial, mode, k, startMs, endMs, err)
		}
		if !reflect.DeepEqual(raw, rawSnapshot) || !reflect.DeepEqual(parts, partsSnapshot) {
			t.Fatalf("trial %d: SplitSegmentTimestamps mutated its inputs!", trial)
		}
		if len(out) != k {
			t.Fatalf("trial %d: len(out)=%d, want %d", trial, len(out), k)
		}

		// Invariant 1: strict monotonicity & raw bounds.
		prevEnd := raw.StartMs
		allAligned := true
		anyAligned := false
		for i, tm := range out {
			if tm.StartMs < prevEnd || tm.EndMs <= tm.StartMs || tm.EndMs > raw.EndMs {
				t.Fatalf("trial %d: invariant violated at part %d: raw=[%d,%d] out=%+v", trial, i, raw.StartMs, raw.EndMs, out)
			}
			prevEnd = tm.EndMs
			if tm.WordAligned {
				anyAligned = true
			} else {
				allAligned = false
			}
		}

		// Invariant 2: uniform whole-segment fallback (never mixed aligned + fallback).
		if anyAligned && !allAligned {
			t.Fatalf("trial %d: mixed WordAligned states in output: %+v", trial, out)
		}
		if !allAligned {
			if out[0].StartMs != raw.StartMs || out[k-1].EndMs != raw.EndMs {
				t.Fatalf("trial %d: proportional fallback endpoints [%d,%d] != raw [%d,%d]",
					trial, out[0].StartMs, out[k-1].EndMs, raw.StartMs, raw.EndMs)
			}
			for i, tm := range out {
				if tm.WordsJSON != "" {
					t.Fatalf("trial %d: proportional fallback part %d has non-empty WordsJSON %q", trial, i, tm.WordsJSON)
				}
				if i > 0 && out[i-1].EndMs != tm.StartMs {
					t.Fatalf("trial %d: proportional fallback gap between part %d and %d: %+v", trial, i-1, i, out)
				}
			}
			continue
		}

		// Invariant 3: subset words_json validity and normalized text consistency.
		for i, tm := range out {
			if tm.WordsJSON == "" {
				continue
			}
			var subWords []provider.ASRWord
			if err := json.Unmarshal([]byte(tm.WordsJSON), &subWords); err != nil || len(subWords) == 0 {
				t.Fatalf("trial %d part %d: invalid subset WordsJSON %q (err=%v)", trial, i, tm.WordsJSON, err)
			}
			var concat strings.Builder
			for wi, sw := range subWords {
				if sw.StartMs < tm.StartMs || sw.EndMs > tm.EndMs || sw.EndMs <= sw.StartMs {
					t.Fatalf("trial %d part %d word %d out of part bounds [%d,%d]: %+v", trial, i, wi, tm.StartMs, tm.EndMs, sw)
				}
				if math.IsNaN(sw.Confidence) || math.IsInf(sw.Confidence, 0) || sw.Confidence < 0 || sw.Confidence > 1 {
					t.Fatalf("trial %d part %d word %d invalid confidence %v", trial, i, wi, sw.Confidence)
				}
				concat.WriteString(sw.Text)
			}
			gotNorm := string(normalizeForAlignmentRunes(concat.String()))
			wantNorm := string(normalizeForAlignmentRunes(parts[i].Text))
			if gotNorm == "" || gotNorm != wantNorm {
				t.Fatalf("trial %d part %d: retained WordsJSON norm %q != part text norm %q", trial, i, gotNorm, wantNorm)
			}
		}
	}
}
