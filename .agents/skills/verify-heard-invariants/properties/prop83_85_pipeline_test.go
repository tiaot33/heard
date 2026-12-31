package pipeline

import (
	json "encoding/json/v2"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

// Property 83C: NormalizeMixedSegments + encodeASRWordsJSON + shiftWordsJSON clamping.
func TestProp83WordShiftAndClamp(t *testing.T) {
	rng := rand.New(rand.NewPCG(8303, 2026))
	for trial := range 1000 {
		nSegs := rng.IntN(5) + 1
		rawSegs := make([]provider.ASRSegment, nSegs)
		for i := range nSegs {
			s := int64(rng.IntN(20000)) - 5000
			e := s + int64(rng.IntN(10000)) - 2000
			nWords := rng.IntN(8)
			words := make([]provider.ASRWord, nWords)
			for wi := range nWords {
				ws := int64(rng.IntN(20000)) - 5000
				we := ws + int64(rng.IntN(5000)) - 1000
				conf := rng.Float64()*3.0 - 1.0
				if wi == 0 && rng.IntN(4) == 0 {
					conf = math.NaN()
				} else if wi == 1 && rng.IntN(4) == 0 {
					conf = math.Inf(1)
				}
				txt := "tok"
				if rng.IntN(5) == 0 {
					txt = "   "
				}
				words[wi] = provider.ASRWord{Text: txt, StartMs: ws, EndMs: we, Confidence: conf}
			}
			rawSegs[i] = provider.ASRSegment{
				StartMs: s,
				EndMs:   e,
				Speaker: "spk_0",
				Text:    "测试内容",
				Words:   words,
			}
		}

		offset := int64(rng.IntN(40000)) - 10000
		norm := NormalizeMixedSegments("sess-1", rawSegs, "2026-01-01T00:00:00Z")
		for _, seg := range norm {
			if seg.StartMs < 0 || seg.EndMs < seg.StartMs {
				t.Fatalf("trial %d invalid seg bounds [%d, %d]", trial, seg.StartMs, seg.EndMs)
			}
			shifted := shiftWordsJSON(seg.WordsJSON, offset)
			if shifted == "" {
				continue
			}
			var words []provider.ASRWord
			if err := json.Unmarshal([]byte(shifted), &words); err != nil {
				t.Fatalf("trial %d invalid shifted JSON: %v", trial, err)
			}
			for wi, w := range words {
				if w.StartMs < 0 || w.EndMs < w.StartMs {
					t.Fatalf("trial %d word %d invalid bounds after shift(%d): %+v", trial, wi, offset, w)
				}
				if math.IsNaN(w.Confidence) || math.IsInf(w.Confidence, 0) || w.Confidence < 0 || w.Confidence > 1 {
					t.Fatalf("trial %d word %d invalid confidence: %v", trial, wi, w.Confidence)
				}
				if strings.TrimSpace(w.Text) == "" {
					t.Fatalf("trial %d word %d empty text survived", trial, wi)
				}
			}
		}
	}
}

// Property 85A: Immutability of window metadata/raw text + speaker/seq/control-char guardrails.
func TestProp85ApplySparseCorrectionsImmutabilityAndGuardrails(t *testing.T) {
	rng := rand.New(rand.NewPCG(8501, 2026))
	adversarialPrefixes := []string{
		"[我]: ", "spk_0: ", "spk_1：", "c1_spk_0: ", "w0_spk_1: ",
		"[seq=0] ", "[我] ", "spk_0 ", "\"[我]: ", "「张三」：", "[我]", "[spk_0]",
	}

	for trial := range 1000 {
		window := []db.TranscriptSegment{
			{
				ID: 101, Seq: 0, SpeakerLabel: "[我]", Channel: "left",
				StartMs: 1000, EndMs: 5000,
				Text:      "我们今天讨论飞数妙计的架构设计和后续排期计划安排。",
				WordsJSON: `[{"text":"我们","start_ms":1000,"end_ms":1500}]`,
			},
			{
				ID: 102, Seq: 1, SpeakerLabel: "张三", Channel: "right",
				StartMs: 6000, EndMs: 12000,
				Text:      "好的我把太瑞框架和本地推理服务的测试结果整理一下。",
				WordsJSON: `[{"text":"好的","start_ms":6000,"end_ms":6500}]`,
			},
		}
		origSnapshot := slices.Clone(window)

		nEdits := rng.IntN(6) + 1
		edits := make([]provider.CorrectionEdit, nEdits)
		for i := range nEdits {
			seq := rng.IntN(4) - 1
			from := "飞数妙计"
			to := "飞书妙记"
			switch rng.IntN(7) {
			case 0:
				pfx := adversarialPrefixes[rng.IntN(len(adversarialPrefixes))]
				from = "我们"
				to = pfx + "我们"
			case 1:
				from = "飞数妙计"
				to = "飞书\n妙记"
			case 2:
				seq = 0
				from = "数妙计"
				to = "书妙记"
			case 3:
				seq = 0
				from = "飞数妙计"
				to = strings.Repeat("长", 40)
			case 4:
				seq = 1
				from = "太瑞"
				to = "Tauri"
			case 5:
				seq = 1
				from = "太瑞"
				to = "Tauri\x00"
			}
			edits[i] = provider.CorrectionEdit{Seq: seq, From: from, To: to}
		}

		for _, audioMode := range []bool{false, true} {
			var applied map[int]string
			if audioMode {
				applied, _ = ApplyAudioSparseCorrections(window, edits)
			} else {
				applied, _ = ApplySparseCorrections(window, edits)
			}
			if !reflect.DeepEqual(window, origSnapshot) {
				t.Fatalf("trial %d audio=%v: mutated input window! got=%+v want=%+v", trial, audioMode, window, origSnapshot)
			}
			for seq, text := range applied {
				if seq != 0 && seq != 1 {
					t.Fatalf("trial %d audio=%v: applied out-of-window seq %d", trial, audioMode, seq)
				}
				if strings.Contains(strings.ToLower(text), "[seq=") {
					t.Fatalf("trial %d audio=%v: applied text contains [seq=: %q", trial, audioMode, text)
				}
				for _, r := range text {
					if r == '\n' || r == '\r' || unicode.IsControl(r) {
						t.Fatalf("trial %d audio=%v: applied text contains control/newline: %q", trial, audioMode, text)
					}
				}
			}
		}
	}
}

// Property 85B: Pure-text mode (audioAttached=false) MUST NEVER accept any edit that
// replaces, spans, or partially overlaps a [Hard Speech] placeholder, and MUST NEVER
// emit a SessionGlossary entry for it (fixed in PR #100).
func TestProp85PureTextNeverAcceptsHardSpeechRewrite(t *testing.T) {
	rng := rand.New(rand.NewPCG(8502, 2026))
	placeholders := []string{"[Hard Speech]", "[hard speech]", "[HARD SPEECH]"}

	for trial := range 300 {
		// Always keep segment >= 32 runes so exceedsRewriteLimit cannot mask a missing check.
		prefixLen := 10 + rng.IntN(16)
		suffixLen := 10 + rng.IntN(16)
		ph := placeholders[rng.IntN(len(placeholders))]
		segText := strings.Repeat("甲", prefixLen) + " " + ph + " " + strings.Repeat("乙", suffixLen)
		window := []db.TranscriptSegment{
			{
				ID: 1, Seq: 0, SpeakerLabel: "spk_0", StartMs: 1000, EndMs: 5000,
				Text: segText,
			},
		}

		// Attack modes: full placeholder, whitespace-padded placeholder, wrapped span,
		// inner substring, left/right boundary overlap, and cross-boundary edit.
		var from string
		switch trial % 7 {
		case 0:
			from = ph
		case 1:
			from = " " + ph + " "
		case 2:
			from = "甲 " + ph + " 乙"
		case 3:
			from = ph[1 : len(ph)-1] // inner substring without brackets ("Hard Speech")
		case 4:
			from = ph[:5] // left boundary overlap ("[Hard")
		case 5:
			from = ph[len(ph)-5:] // right boundary overlap ("eech]")
		case 6:
			from = "甲 " + ph[:4] // crosses into placeholder from left
		}

		edit := provider.CorrectionEdit{
			Seq:  0,
			From: from,
			To:   "模型编造的话",
		}
		applied, confirmed, rejected := applySparseCorrectionsWithGlossary(window, []provider.CorrectionEdit{edit}, false)
		if len(applied) != 0 || len(confirmed) != 0 || rejected != 1 {
			t.Fatalf("trial %d (mode=%d): pure-text mode ACCEPTED [Hard Speech] edit!\n  input=%q\n  edit=%+v\n  applied=%+v\n  confirmed=%+v\n  rejected=%d",
				trial, trial%7, segText, edit, applied, confirmed, rejected)
		}
	}
}

// Property 120A: ApplyAudioRefinementOps invariants across randomized dual-track
// and single-track adversarial ops (immutability, channel hard boundaries,
// single-track [我] ban, cross-window spk_new_* isolation, speed/repetition/drop
// limits, monotonic split timestamps, and non-empty asset preservation).
func TestProp120ApplyAudioRefinementOpsInvariants(t *testing.T) {
	rng := rand.New(rand.NewPCG(12001, 2026))
	adversarialSpeakers := []string{
		"[我]", "spk_0", "spk_1", "spk_new_1", "spk_new_2", "spk_new_0",
		"张三", "Alice", "", "spk_0\n",
	}
	adversarialTexts := []string{
		"听原声救回的完整合规中文句子。",
		"",
		"   ",
		"包含换行\n的非法句子",
		"包含控制字符\x00的句子",
		"[我]: 注入说话人前缀",
		"[seq=0] 注入序号前缀",
		"我们需要确认，我们需要确认，我们需要确认，我们需要确认",
		strings.Repeat("哈", 12),
		strings.Repeat("一二三四五六七八九十甲乙丙丁戊己庚辛壬癸", 12), // 240 chars -> exceeds speed limit for short segments
		"简短合法子句",
	}

	for trial := range 1000 {
		dualTrack := rng.IntN(2) == 1
		nSegs := rng.IntN(5) + 1
		window := make([]db.TranscriptSegment, nSegs)
		curMs := int64(0)
		for i := range nSegs {
			durMs := int64(rng.IntN(20_000) + 500)
			if i == 0 && rng.IntN(5) == 0 {
				durMs = 1 // tiny duration to exercise SplitSegmentTimestamps error rejection
			}
			ch := ChannelMixed
			spk := "spk_0"
			if dualTrack {
				if rng.IntN(2) == 0 {
					ch = ChannelLeft
					spk = "[我]"
				} else {
					ch = ChannelRight
					spk = "spk_0"
				}
			}
			txt := "前置转写原始台词内容。"
			if rng.IntN(4) == 0 {
				txt = strings.Repeat("较长原始台词内容测试", 5) // 50 chars (> 40 drop limit)
			}
			window[i] = db.TranscriptSegment{
				ID:           int64(i + 1),
				SessionID:    "prop-sess",
				AssetID:      "prop-asset",
				Seq:          i,
				SpeakerLabel: spk,
				Channel:      ch,
				StartMs:      curMs,
				EndMs:        curMs + durMs,
				Text:         txt,
				WordsJSON:    `[{"text":"前置","start_ms":` + strings.TrimSpace(string(rune('0'))) + `,"end_ms":10}]`,
				SourceRawID:  int64(i + 1),
			}
			curMs += durMs + 100
		}
		origSnapshot := slices.Clone(window)

		nOps := rng.IntN(nSegs + 3)
		ops := make([]provider.AudioRefinementOp, nOps)
		for i := range nOps {
			seq := rng.IntN(nSegs+2) - 1
			switch rng.IntN(4) {
			case 0:
				ops[i] = provider.AudioRefinementOp{
					Seq:     seq,
					Action:  provider.AudioRefinementActionRewrite,
					Text:    adversarialTexts[rng.IntN(len(adversarialTexts))],
					Speaker: adversarialSpeakers[rng.IntN(len(adversarialSpeakers))],
				}
			case 1:
				nParts := rng.IntN(10)
				parts := make([]provider.AudioRefinementSplitSegment, nParts)
				for pi := range nParts {
					parts[pi] = provider.AudioRefinementSplitSegment{
						Speaker: adversarialSpeakers[rng.IntN(len(adversarialSpeakers))],
						Text:    adversarialTexts[rng.IntN(len(adversarialTexts))],
					}
				}
				ops[i] = provider.AudioRefinementOp{
					Seq:      seq,
					Action:   provider.AudioRefinementActionSplit,
					Segments: parts,
				}
			case 2:
				ops[i] = provider.AudioRefinementOp{
					Seq:    seq,
					Action: provider.AudioRefinementActionDrop,
					Reason: "noise",
				}
			default:
				ops[i] = provider.AudioRefinementOp{
					Seq:    seq,
					Action: "unknown_action",
				}
			}
		}

		known := []string{"spk_0", "spk_1"}
		if dualTrack {
			known = append(known, "[我]")
		}
		res := ApplyAudioRefinementOps(window, ops, AudioRefinementOptions{
			DualTrack:      dualTrack,
			KnownSpeakers:  known,
			NextSpeakerNum: 2,
			AllowDropAll:   false,
		})

		// 1. Input immutability.
		if !reflect.DeepEqual(window, origSnapshot) {
			t.Fatalf("trial %d: ApplyAudioRefinementOps mutated input window", trial)
		}
		// 2. Non-empty asset preservation when AllowDropAll=false.
		if len(res.Segments) == 0 {
			t.Fatalf("trial %d: dropped entire window to 0 segments", trial)
		}

		rawByID := make(map[int64]db.TranscriptSegment, len(window))
		for _, r := range window {
			rawByID[r.ID] = r
		}
		splitChildrenByRaw := make(map[int64][]db.TranscriptSegment)

		for _, seg := range res.Segments {
			raw, ok := rawByID[seg.SourceRawID]
			if !ok {
				t.Fatalf("trial %d: invalid SourceRawID %d", trial, seg.SourceRawID)
			}
			if !db.IsValidRefinementKind(seg.RefinementKind) {
				t.Fatalf("trial %d: invalid RefinementKind %q", trial, seg.RefinementKind)
			}
			if seg.StartMs < raw.StartMs || seg.EndMs > raw.EndMs || seg.StartMs > seg.EndMs {
				t.Fatalf("trial %d: segment timestamps [%d,%d] out of raw bounds [%d,%d]", trial, seg.StartMs, seg.EndMs, raw.StartMs, raw.EndMs)
			}
			if strings.TrimSpace(seg.SpeakerLabel) == "" {
				t.Fatalf("trial %d: empty speaker label", trial)
			}
			// 3. Dual-track & single-track hard boundaries.
			if dualTrack {
				if raw.Channel == ChannelLeft {
					if seg.SpeakerLabel != "[我]" {
						t.Fatalf("trial %d: dual-track left reassigned to %q", trial, seg.SpeakerLabel)
					}
					if seg.RefinementKind == db.RefinementKindSplit {
						t.Fatalf("trial %d: dual-track left was split", trial)
					}
				} else if seg.SpeakerLabel == "[我]" {
					t.Fatalf("trial %d: dual-track right assigned to [我]", trial)
				}
			} else if seg.SpeakerLabel == "[我]" {
				t.Fatalf("trial %d: single-track assigned to literal [我]", trial)
			}

			// 4. Text safety on modified segments.
			eff := seg.EffectiveText()
			if strings.TrimSpace(eff) == "" {
				t.Fatalf("trial %d: empty effective text", trial)
			}
			if seg.RefinementKind != db.RefinementKindNone {
				if strings.Contains(strings.ToLower(eff), "[seq=") {
					t.Fatalf("trial %d: modified text contains [seq=: %q", trial, eff)
				}
				for _, r := range eff {
					if r == '\n' || r == '\r' || unicode.IsControl(r) {
						t.Fatalf("trial %d: modified text contains control/newline: %q", trial, eff)
					}
				}
			}
			// 5. Rewrite/split field contracts aligned with #119.
			switch seg.RefinementKind {
			case db.RefinementKindRewrite, db.RefinementKindRewriteSpeaker:
				if seg.Text != raw.Text || seg.WordsJSON != "" {
					t.Fatalf("trial %d: rewrite must preserve raw Text and clear WordsJSON: %+v", trial, seg)
				}
			case db.RefinementKindSpeakerFixed:
				if seg.CorrectedText != "" || seg.WordsJSON != raw.WordsJSON {
					t.Fatalf("trial %d: speaker_fixed must keep CorrectedText empty and preserve WordsJSON: %+v", trial, seg)
				}
			case db.RefinementKindSplit:
				if seg.CorrectedText != "" {
					t.Fatalf("trial %d: split child must have empty CorrectedText: %+v", trial, seg)
				}
				splitChildrenByRaw[seg.SourceRawID] = append(splitChildrenByRaw[seg.SourceRawID], seg)
			}
		}

		// 6. Split monotonicity & count bounds.
		for rawID, children := range splitChildrenByRaw {
			if len(children) < 2 || len(children) > 8 {
				t.Fatalf("trial %d raw %d: invalid split count %d", trial, rawID, len(children))
			}
			for i := range children {
				if children[i].EndMs <= children[i].StartMs {
					t.Fatalf("trial %d raw %d child %d: non-positive duration [%d,%d]", trial, rawID, i, children[i].StartMs, children[i].EndMs)
				}
				if i > 0 && children[i].StartMs < children[i-1].EndMs {
					t.Fatalf("trial %d raw %d: non-monotonic split children %d..%d", trial, rawID, children[i-1].EndMs, children[i].StartMs)
				}
			}
		}

		// 7. Cross-window spk_new_1 isolation: a second window using res.NextSpeakerNum must never collide.
		if len(res.AllocatedNewLabels) > 0 {
			w2 := []db.TranscriptSegment{{
				ID: 99, Seq: 0, SpeakerLabel: "spk_0", Channel: ChannelMixed,
				StartMs: 240_000, EndMs: 245_000, Text: "下一窗口", SourceRawID: 99,
			}}
			res2 := ApplyAudioRefinementOps(w2, []provider.AudioRefinementOp{{
				Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: "下一窗口", Speaker: "spk_new_1",
			}}, AudioRefinementOptions{
				KnownSpeakers:  []string{"spk_0", "spk_1"},
				NextSpeakerNum: res.NextSpeakerNum,
			})
			allocated2 := res2.Segments[0].SpeakerLabel
			for _, allocated1 := range res.AllocatedNewLabels {
				if allocated2 == allocated1 {
					t.Fatalf("trial %d: cross-window spk_new_1 collided on %q", trial, allocated2)
				}
			}
		}
	}
}
