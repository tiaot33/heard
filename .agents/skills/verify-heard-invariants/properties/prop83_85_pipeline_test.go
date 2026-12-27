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
