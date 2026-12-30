package pipeline

import (
	json "encoding/json/v2"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestEstimateTokensMultilingual(t *testing.T) {
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("EstimateTokens('') = %d, want 0", got)
	}
	if got := EstimateTokens("a"); got != 1 {
		t.Fatalf("EstimateTokens('a') = %d, want 1", got)
	}
	if got := EstimateTokens(strings.Repeat("a", 100)); got != 30 {
		t.Fatalf("EstimateTokens(100 ASCII) = %d, want 30", got)
	}
	if got := EstimateTokens("café résumé"); got != 4 {
		// 11 Latin/ASCII runes * 0.3 = 3.3 -> ceil = 4
		t.Fatalf("EstimateTokens('café résumé') = %d, want 4", got)
	}
	if got := EstimateTokens(strings.Repeat("汉", 100)); got != 120 {
		t.Fatalf("EstimateTokens(100 Han) = %d, want 120", got)
	}
	if got := EstimateTokens(strings.Repeat("あ", 50) + strings.Repeat("ア", 50)); got != 200 {
		t.Fatalf("EstimateTokens(100 Kana) = %d, want 200", got)
	}
	if got := EstimateTokens(strings.Repeat("한", 100)); got != 200 {
		t.Fatalf("EstimateTokens(100 Hangul) = %d, want 200", got)
	}
	// Mixed ZH/EN: 10 Han (12.0) + 10 ASCII (3.0) = 15.0 -> 15 tokens.
	if got := EstimateTokens(strings.Repeat("中", 10) + strings.Repeat("x", 10)); got != 15 {
		t.Fatalf("EstimateTokens(mixed ZH/EN) = %d, want 15", got)
	}
}

func TestBuildCorrectionWindowsMultilingualAndTokenBudget(t *testing.T) {
	if got := BuildCorrectionWindows(nil, CorrectionWindowOptions{}); got != nil {
		t.Fatalf("empty segments = %+v, want nil", got)
	}

	// Normal 1-2 hour Chinese/mixed meeting (~450 segments) must fit in a single default 32k window.
	normalMeeting := make([]db.TranscriptSegment, 450)
	for i := range normalMeeting {
		normalMeeting[i] = db.TranscriptSegment{
			Seq:          i,
			SpeakerLabel: "spk_0",
			Text:         fmt.Sprintf("第%03d句：我们讨论了SQLite检索性能和Tauri桌面端录音方案。", i),
		}
	}
	singleWins := BuildCorrectionWindows(normalMeeting, CorrectionWindowOptions{
		PromptOverhead: provider.CorrectTranscriptRequest{
			SessionTitle: "双周技术评审",
			SourceType:   "desktop_macos",
			SourceApp:    "feishu",
			Tags:         []string{"架构", "录音"},
			Speakers:     []string{"[我]", "spk_0"},
			Hotwords:     []string{"Tauri", "SQLite", "飞书妙记"},
		},
	})
	if len(singleWins) != 1 {
		t.Fatalf("normal 450-segment meeting split into %d windows, want 1", len(singleWins))
	}
	if len(singleWins[0].ContextBefore) != 0 || len(singleWins[0].ContextAfter) != 0 || len(singleWins[0].Segments) != 450 {
		t.Fatalf("unexpected single window shape: before=%d body=%d after=%d",
			len(singleWins[0].ContextBefore), len(singleWins[0].Segments), len(singleWins[0].ContextAfter))
	}

	// Test multilingual long transcripts that exceed the window budget and must split with 6..=20 overlap.
	cases := []struct {
		name      string
		makeText  func(i int) string
		maxTokens int
	}{
		{
			name: "chinese",
			makeText: func(i int) string {
				return fmt.Sprintf("第%03d段中文会议记录：%s", i, strings.Repeat("讨论项目里程碑与接口契约细节", 3))
			},
			maxTokens: 3200,
		},
		{
			name: "english",
			makeText: func(i int) string {
				return fmt.Sprintf("Segment %03d: %s", i, strings.Repeat("reviewing architecture boundaries and storage benchmarks ", 3))
			},
			maxTokens: 3200,
		},
		{
			name: "mixed_zh_en",
			makeText: func(i int) string {
				return fmt.Sprintf("第%03d段：确认 CoreAudio Process Tap 与 WASAPI Loopback 在多设备切换下的恢复逻辑。", i)
			},
			maxTokens: 3200,
		},
		{
			name: "japanese_kana",
			makeText: func(i int) string {
				return fmt.Sprintf("第%03d段：%s", i, strings.Repeat("こんにちはミーティングの議事録を確認します", 2))
			},
			maxTokens: 3200,
		},
		{
			name: "korean_hangul",
			makeText: func(i int) string {
				return fmt.Sprintf("세그먼트%03d: %s", i, strings.Repeat("회의록 전사 교정 테스트를 진행합니다 ", 2))
			},
			maxTokens: 3200,
		},
	}

	overhead := provider.CorrectTranscriptRequest{
		SessionTitle: "超长跨国评审",
		SourceType:   "desktop_macos",
		SourceApp:    "zoom",
		Tags:         []string{"多语言", "性能"},
		Speakers:     []string{"[我]", "spk_0", "spk_1"},
		Hotwords:     []string{"CoreAudio", "WASAPI", "SQLite"},
		SessionGlossary: []provider.GlossaryEntry{
			{From: "太瑞", To: "Tauri"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			segs := make([]db.TranscriptSegment, 120)
			for i := range segs {
				segs[i] = db.TranscriptSegment{
					Seq:          i,
					SpeakerLabel: "spk_0",
					Text:         tc.makeText(i),
				}
			}
			wins := BuildCorrectionWindows(segs, CorrectionWindowOptions{
				MaxWindowTokens: tc.maxTokens,
				ContextTokens:   DefaultCorrectionContextTokens,
				PromptOverhead:  overhead,
			})
			if len(wins) < 2 {
				t.Fatalf("expected multi-window split for %s, got %d window(s)", tc.name, len(wins))
			}

			expectedSeq := 0
			for idx, win := range wins {
				if len(win.Segments) == 0 {
					t.Fatalf("window %d has no segments", idx)
				}
				for _, seg := range win.Segments {
					if seg.Seq != expectedSeq {
						t.Fatalf("window %d seq=%d, want %d (gap or out of order)", idx, seg.Seq, expectedSeq)
					}
					expectedSeq++
				}

				if idx == 0 {
					if len(win.ContextBefore) != 0 {
						t.Fatalf("window 0 should have no ContextBefore, got %d", len(win.ContextBefore))
					}
				} else {
					availBefore := win.Segments[0].Seq
					minWant := min(MinCorrectionContextSegments, availBefore)
					if len(win.ContextBefore) < minWant || len(win.ContextBefore) > MaxCorrectionContextSegments {
						t.Fatalf("window %d ContextBefore len=%d, want [%d..%d]", idx, len(win.ContextBefore), minWant, MaxCorrectionContextSegments)
					}
					if last := win.ContextBefore[len(win.ContextBefore)-1].Seq; last != win.Segments[0].Seq-1 {
						t.Fatalf("window %d ContextBefore last seq=%d, want %d", idx, last, win.Segments[0].Seq-1)
					}
				}

				if idx == len(wins)-1 {
					if len(win.ContextAfter) != 0 {
						t.Fatalf("last window should have no ContextAfter, got %d", len(win.ContextAfter))
					}
				} else {
					lastSeq := win.Segments[len(win.Segments)-1].Seq
					availAfter := len(segs) - 1 - lastSeq
					minWant := min(MinCorrectionContextSegments, availAfter)
					if len(win.ContextAfter) < minWant || len(win.ContextAfter) > MaxCorrectionContextSegments {
						t.Fatalf("window %d ContextAfter len=%d, want [%d..%d]", idx, len(win.ContextAfter), minWant, MaxCorrectionContextSegments)
					}
					if first := win.ContextAfter[0].Seq; first != lastSeq+1 {
						t.Fatalf("window %d ContextAfter first seq=%d, want %d", idx, first, lastSeq+1)
					}
				}

				req := overhead
				req.ContextBefore = toCorrectionLines(win.ContextBefore)
				req.Window = toCorrectionLines(win.Segments)
				req.ContextAfter = toCorrectionLines(win.ContextAfter)
				if est := EstimateCorrectionPromptTokens(req); len(win.Segments) > 1 && est > tc.maxTokens {
					t.Fatalf("window %d estimated tokens=%d exceeds budget %d", idx, est, tc.maxTokens)
				}
			}
			if expectedSeq != len(segs) {
				t.Fatalf("covered %d segments, want %d", expectedSeq, len(segs))
			}
		})
	}
}

func TestBuildCorrectionWindowsContextClampingAndOverhead(t *testing.T) {
	// Short filler segments ("嗯") should clamp overlap at MaxCorrectionContextSegments (20), not unlimited.
	shortSegs := make([]db.TranscriptSegment, 120)
	for i := range shortSegs {
		shortSegs[i] = db.TranscriptSegment{Seq: i, SpeakerLabel: "spk_0", Text: "嗯好的"}
	}
	shortWins := BuildCorrectionWindows(shortSegs, CorrectionWindowOptions{
		MaxWindowTokens: 1200,
		ContextTokens:   DefaultCorrectionContextTokens,
	})
	if len(shortWins) < 2 {
		t.Fatalf("expected >= 2 windows for short segments under 1200 budget, got %d", len(shortWins))
	}
	if got := len(shortWins[1].ContextBefore); got != MaxCorrectionContextSegments {
		t.Fatalf("short segment ContextBefore = %d, want max clamp %d", got, MaxCorrectionContextSegments)
	}

	// Long segments (~200 tokens each) should still clamp overlap to at least MinCorrectionContextSegments (6).
	longSegs := make([]db.TranscriptSegment, 30)
	for i := range longSegs {
		longSegs[i] = db.TranscriptSegment{Seq: i, SpeakerLabel: "spk_0", Text: strings.Repeat("长段会议逐字稿正文内容", 16)}
	}
	longWins := BuildCorrectionWindows(longSegs, CorrectionWindowOptions{
		MaxWindowTokens: 4500,
		ContextTokens:   DefaultCorrectionContextTokens,
	})
	if len(longWins) < 2 {
		t.Fatalf("expected >= 2 windows for long segments, got %d", len(longWins))
	}
	if got := len(longWins[0].ContextAfter); got != MinCorrectionContextSegments {
		t.Fatalf("long segment ContextAfter = %d, want min clamp %d", got, MinCorrectionContextSegments)
	}

	// Heavy hotwords overhead must shrink window segment count to respect the total token budget.
	heavyHotwords := make([]string, 200)
	for i := range heavyHotwords {
		heavyHotwords[i] = fmt.Sprintf("专有项目术语编号%03d", i)
	}
	plainWins := BuildCorrectionWindows(shortSegs, CorrectionWindowOptions{MaxWindowTokens: 3000, ContextTokens: -1})
	heavyOverhead := provider.CorrectTranscriptRequest{Hotwords: heavyHotwords}
	heavyWins := BuildCorrectionWindows(shortSegs, CorrectionWindowOptions{
		MaxWindowTokens: 3000,
		ContextTokens:   -1,
		PromptOverhead:  heavyOverhead,
	})
	if len(heavyWins) <= len(plainWins) {
		t.Fatalf("expected heavy hotwords overhead to require more windows: plain=%d heavy=%d", len(plainWins), len(heavyWins))
	}
	for idx, w := range heavyWins {
		if len(w.ContextBefore) != 0 || len(w.ContextAfter) != 0 {
			t.Fatalf("ContextTokens=-1 should disable overlap, got before=%d after=%d", len(w.ContextBefore), len(w.ContextAfter))
		}
		req := heavyOverhead
		req.Window = toCorrectionLines(w.Segments)
		if est := EstimateCorrectionPromptTokens(req); len(w.Segments) > 1 && est > 3000 {
			t.Fatalf("heavy window %d estimated tokens=%d > 3000", idx, est)
		}
	}
}

func TestApplySparseCorrectionsValidation(t *testing.T) {
	window := []db.TranscriptSegment{
		{Seq: 10, Text: "我们今天评审飞数妙计和太瑞的桌面架构方案。"},
		{Seq: 11, Text: "这个方案里太瑞出现一次，太瑞又出现了一次，都应该修。"},
		{Seq: 12, Text: "原文包含重复字母aaa用来测试重叠匹配。"},
		{Seq: 13, Text: "这是一段超过十二个字用来验证防改写上限的正常会议逐字稿。"},
		{Seq: 14, Text: "太瑞框架"},
		{Seq: 15, Text: "前段飞数妙计要修，后段重叠区域ABCD用来测试冲突过滤。"},
		{Seq: 16, Text: "删除整句"},
		{Seq: 17, Text: "我们的方案和你们的方案都需要确认。"},
	}
	origSnapshot := make([]string, len(window))
	for i, s := range window {
		origSnapshot[i] = s.Text
	}

	tooLong := strings.Repeat("字", 33)
	edits := []provider.CorrectionEdit{
		// Valid multi-edit on seq 10
		{Seq: 10, From: "太瑞", To: "Tauri"},
		{Seq: 10, From: "飞数妙计", To: "飞书妙记"},
		// Out-of-window seq
		{Seq: 99, From: "飞数", To: "飞书"},
		// Empty / no-op / overlong / control chars
		{Seq: 10, From: "", To: "x"},
		{Seq: 10, From: "架构", To: "架构"},
		{Seq: 10, From: tooLong, To: "短"},
		{Seq: 10, From: "方案", To: tooLong},
		{Seq: 10, From: "方案", To: "方案\n换行"},
		{Seq: 10, From: "方案", To: "方案\t制表"},
		// Missing from
		{Seq: 10, From: "不存在的词", To: "新词"},
		// Multi-occurrence >= 2 runes must replace all non-overlapping occurrences
		{Seq: 11, From: "太瑞", To: "Tauri"},
		// Overlapping self-match ambiguity ("aa" appears overlapping in "aaa") must still be rejected
		{Seq: 12, From: "aa", To: "bb"},
		// Single overlong rewrite (> 50% of 28 runes = 14)
		{Seq: 13, From: "这是一段超过十二个字用来验证防改写", To: "完全重写的会议逐字稿摘要内容说明文字"},
		// Short segment (<= 12 runes) hotword fix is allowed
		{Seq: 14, From: "太瑞", To: "Tauri"},
		// Valid edit + overlapping conflict pair on seq 15
		{Seq: 15, From: "飞数妙计", To: "飞书妙记"},
		{Seq: 15, From: "ABC", To: "123"},
		{Seq: 15, From: "BCD", To: "456"},
		// Emptying whole segment must be rejected
		{Seq: 16, From: "删除整句", To: ""},
		// Single-rune multi-occurrence must still be rejected
		{Seq: 17, From: "的", To: "地"},
	}

	applied, rejected := ApplySparseCorrections(window, edits)

	for i, s := range window {
		if s.Text != origSnapshot[i] {
			t.Fatalf("window[%d].Text mutated: got %q, want %q", i, s.Text, origSnapshot[i])
		}
	}

	if got := applied[10]; got != "我们今天评审飞书妙记和Tauri的桌面架构方案。" {
		t.Fatalf("applied[10] = %q", got)
	}
	if got := applied[11]; got != "这个方案里Tauri出现一次，Tauri又出现了一次，都应该修。" {
		t.Fatalf("applied[11] = %q", got)
	}
	if got := applied[14]; got != "Tauri框架" {
		t.Fatalf("applied[14] = %q, want Tauri框架", got)
	}
	if got := applied[15]; got != "前段飞书妙记要修，后段重叠区域ABCD用来测试冲突过滤。" {
		t.Fatalf("applied[15] = %q", got)
	}
	if _, ok := applied[17]; ok {
		t.Fatalf("single-rune multi-occurrence on seq 17 should be rejected, got %q", applied[17])
	}
	if len(applied) != 4 {
		t.Fatalf("len(applied) = %d, want 4: %+v", len(applied), applied)
	}
	// Total edits: 19; accepted: 5 (2 on seq 10, 1 on seq 11, 1 on seq 14, 1 on seq 15); rejected: 14.
	if rejected != 14 {
		t.Fatalf("rejected = %d, want 14", rejected)
	}
}

func TestApplySparseCorrectionsMultiOccurrenceGuards(t *testing.T) {
	window := []db.TranscriptSegment{
		{Seq: 1, Text: "我们用非书同步文档，然后用非书发通知，最后再看非书日历。"},
		{Seq: 2, Text: "非书和非书还有非书"},
		{Seq: 3, Text: "讨论飞数和飞数妙计的差异与导出逻辑。"},
		{Seq: 4, Text: "他的思路和我的思路一致。"},
		{Seq: 5, Text: "请把在次确认改为再次确认。"},
	}

	edits := []provider.CorrectionEdit{
		// 3 occurrences of 2-rune word within rewrite limit (6 / 27 runes <= 50%) -> PASS
		{Seq: 1, From: "非书", To: "飞书"},
		// 3 occurrences of 2-rune word exceeding rewrite limit (6 / 9 runes > 50%) -> REJECT
		{Seq: 2, From: "非书", To: "飞书"},
		// Multi-occurrence edit overlapping another edit on seq 3 -> BOTH REJECTED
		{Seq: 3, From: "飞数", To: "飞书"},
		{Seq: 3, From: "飞数妙计", To: "飞书妙记"},
		// 1-rune multi-occurrence -> REJECT
		{Seq: 4, From: "的", To: "地"},
		// 1-rune single occurrence -> PASS (and should not enter session glossary)
		{Seq: 5, From: "在", To: "再"},
	}

	applied, confirmed, rejected := applySparseCorrectionsWithGlossary(window, edits, false)
	if got := applied[1]; got != "我们用飞书同步文档，然后用飞书发通知，最后再看飞书日历。" {
		t.Fatalf("applied[1] = %q", got)
	}
	if _, ok := applied[2]; ok {
		t.Fatalf("seq 2 should be rejected for exceeding rewrite limit, got %q", applied[2])
	}
	if _, ok := applied[3]; ok {
		t.Fatalf("seq 3 conflicting multi-occurrence edits should be rejected, got %q", applied[3])
	}
	if _, ok := applied[4]; ok {
		t.Fatalf("seq 4 1-rune multi-occurrence should be rejected, got %q", applied[4])
	}
	if got := applied[5]; got != "请把再次确认改为再次确认。" {
		t.Fatalf("applied[5] = %q", got)
	}
	if rejected != 4 {
		t.Fatalf("rejected = %d, want 4", rejected)
	}
	if len(confirmed) != 1 || confirmed[0] != (provider.GlossaryEntry{From: "非书", To: "飞书"}) {
		t.Fatalf("confirmed glossary = %+v, want [{From:非书 To:飞书}]", confirmed)
	}
}

func TestApplySparseCorrectionsCumulativeRewriteGuard(t *testing.T) {
	// 16 runes total (> 12); two non-overlapping edits of 5 runes each => 10/16 > 50%.
	window := []db.TranscriptSegment{
		{Seq: 1, Text: "甲乙丙丁戊己庚辛壬癸子丑寅卯辰巳"},
	}
	edits := []provider.CorrectionEdit{
		{Seq: 1, From: "甲乙丙丁戊", To: "一二三四五"},
		{Seq: 1, From: "壬癸子丑寅", To: "六七八九十"},
	}
	applied, rejected := ApplySparseCorrections(window, edits)
	if len(applied) != 0 {
		t.Fatalf("expected cumulative >50%% rewrite to be rejected, got applied=%+v", applied)
	}
	if rejected != 2 {
		t.Fatalf("rejected = %d, want 2", rejected)
	}
}

func TestApplySparseCorrectionsShortSegmentAndBlankToGuards(t *testing.T) {
	window := []db.TranscriptSegment{
		{Seq: 0, Text: "不同意"},
		{Seq: 1, Text: "甲乙丙丁戊己庚辛壬癸子丑"},
		{Seq: 2, Text: "太瑞框架"},
		{Seq: 3, Text: "用威斯帕转写"},
	}

	edits := []provider.CorrectionEdit{
		// Blank / whitespace To must be rejected (prevents polarity flip "不同意" -> "同意")
		{Seq: 0, From: "不", To: ""},
		{Seq: 0, From: "不", To: "   "},
		// Full-segment replacement on short segment must be rejected
		{Seq: 0, From: "不同意", To: "批准了额外的一百万元采购预算"},
		// Excessive net growth on short segment must be rejected
		{Seq: 0, From: "意", To: "同意批准额外一百万预算"},
		// Legitimate short-segment hotword fixes must remain allowed
		{Seq: 2, From: "太瑞", To: "Tauri"},
		{Seq: 3, From: "威斯帕", To: "Whisper"},
	}

	// 12 distinct Chinese chars each expanded to 32 chars (12 -> 384) must all be rejected.
	for _, r := range []rune(window[1].Text) {
		edits = append(edits, provider.CorrectionEdit{
			Seq:  1,
			From: string(r),
			To:   strings.Repeat("扩", 32),
		})
	}

	applied, rejected := ApplySparseCorrections(window, edits)
	if len(applied) != 2 || applied[2] != "Tauri框架" || applied[3] != "用Whisper转写" {
		t.Fatalf("unexpected applied map: %+v", applied)
	}
	if _, ok := applied[0]; ok {
		t.Fatalf("seq 0 should not be modified, got %q", applied[0])
	}
	if _, ok := applied[1]; ok {
		t.Fatalf("seq 1 should not be modified, got %q", applied[1])
	}
	// 4 invalid edits on seq 0 + 12 invalid edits on seq 1 = 16 rejected.
	if rejected != 16 {
		t.Fatalf("rejected = %d, want 16", rejected)
	}

	// Cumulative >50% original rune replacement on <=12 rune segment must also be rejected.
	var cumEdits []provider.CorrectionEdit
	for _, r := range []rune(window[1].Text)[:7] {
		cumEdits = append(cumEdits, provider.CorrectionEdit{Seq: 1, From: string(r), To: "替"})
	}
	appliedCum, rejectedCum := ApplySparseCorrections(window, cumEdits)
	if len(appliedCum) != 0 || rejectedCum != 7 {
		t.Fatalf("cumulative short-segment rewrite = (%+v, %d), want (empty, 7)", appliedCum, rejectedCum)
	}
}

func buildPerfCorrectionFixture() ([]db.TranscriptSegment, [][]provider.CorrectionEdit, int) {
	const totalSegments = 500
	typoPairs := []struct {
		wrong string
		right string
	}{
		{"飞数妙计", "飞书妙记"},
		{"太瑞", "Tauri"},
		{"思快莱特", "SQLite"},
		{"威斯帕", "Whisper"},
		{"迪普格拉姆", "Deepgram"},
	}

	segs := make([]db.TranscriptSegment, totalSegments)
	rawChars := 0
	typoSeqs := make(map[int]struct{ wrong, right string }, 40)
	for i := range 40 {
		seq := i*12 + 3
		pair := typoPairs[i%len(typoPairs)]
		typoSeqs[seq] = pair
	}

	for i := range totalSegments {
		spk := "spk_0"
		if i%2 == 0 {
			spk = "[我]"
		}
		var text string
		if pair, hasTypo := typoSeqs[i]; hasTypo {
			text = fmt.Sprintf("第%03d段会议记录：我们确认这一阶段在%s的集成方案已经通过评审，并同步更新了低配服务器部署参数。", i, pair.wrong)
		} else {
			text = fmt.Sprintf("第%03d段会议记录：服务端保持单文件数据库与双轨音频解耦架构，确认检索延迟和内存占用都满足目标。", i)
		}
		segs[i] = db.TranscriptSegment{
			Seq:          i,
			SpeakerLabel: spk,
			StartMs:      int64(i * 7000),
			EndMs:        int64(i*7000 + 6200),
			Text:         text,
		}
		rawChars += utf8.RuneCountInString(text)
	}

	windows := BuildCorrectionWindows(segs, CorrectionWindowOptions{})
	editsPerWindow := make([][]provider.CorrectionEdit, len(windows))
	for wIdx, win := range windows {
		for _, seg := range win.Segments {
			if pair, ok := typoSeqs[seg.Seq]; ok {
				editsPerWindow[wIdx] = append(editsPerWindow[wIdx], provider.CorrectionEdit{
					Seq:  seg.Seq,
					From: pair.wrong,
					To:   pair.right,
				})
			}
		}
	}
	return segs, editsPerWindow, rawChars
}

func TestPerfCorrection500Segments40Typos(t *testing.T) {
	segs, editsPerWindow, rawChars := buildPerfCorrectionFixture()

	patchChars := 0
	for _, edits := range editsPerWindow {
		if edits == nil {
			edits = []provider.CorrectionEdit{}
		}
		b, err := json.Marshal(provider.CorrectTranscriptResult{Edits: edits})
		if err != nil {
			t.Fatalf("marshal sparse patch: %v", err)
		}
		patchChars += utf8.RuneCount(b)
	}

	ratioPct := float64(patchChars) * 100.0 / float64(rawChars)
	t.Logf("sparse patch ratio: patch_chars=%d raw_chars=%d ratio=%.2f%% (gate <= 15.00%%)", patchChars, rawChars, ratioPct)
	if ratioPct > 15.0 {
		t.Fatalf("sparse patch JSON ratio %.2f%% > 15%% (%d / %d)", ratioPct, patchChars, rawChars)
	}

	const trials = 25
	durations := make([]time.Duration, 0, trials)
	for trial := range trials {
		start := time.Now()
		windows := BuildCorrectionWindows(segs, CorrectionWindowOptions{})
		totalApplied := 0
		totalRejected := 0
		for wIdx, win := range windows {
			applied, rejected := ApplySparseCorrections(win.Segments, editsPerWindow[wIdx])
			totalApplied += len(applied)
			totalRejected += rejected
		}
		elapsed := time.Since(start)
		if totalApplied != 40 || totalRejected != 0 {
			t.Fatalf("trial %d applied=%d rejected=%d, want (40, 0)", trial, totalApplied, totalRejected)
		}
		durations = append(durations, elapsed)
	}

	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	p50 := sorted[len(sorted)/2]
	maxLat := sorted[len(sorted)-1]
	t.Logf("500 segments / 40 typos local patch validation+apply (%d trials): p50=%v max=%v (gate <= 10ms)", trials, p50, maxLat)

	if raceDetectorEnabled {
		t.Log("skipping strict <=10ms wall-clock assertion under -race")
		return
	}
	if maxLat > 10*time.Millisecond {
		t.Fatalf("perf gate FAILED: max local patch apply %v > 10ms (p50=%v)", maxLat, p50)
	}
}

func BenchmarkApplySparseCorrections500Segments40Typos(b *testing.B) {
	segs, editsPerWindow, _ := buildPerfCorrectionFixture()
	windows := BuildCorrectionWindows(segs, CorrectionWindowOptions{})

	for b.Loop() {
		totalApplied := 0
		for wIdx, win := range windows {
			applied, _ := ApplySparseCorrections(win.Segments, editsPerWindow[wIdx])
			totalApplied += len(applied)
		}
		if totalApplied != 40 {
			b.Fatalf("totalApplied = %d, want 40", totalApplied)
		}
	}
}

func TestApplySparseCorrectionsShortUtteranceAndContextBeforeEffectiveText(t *testing.T) {
	// 1. Short single-word utterances (fromRunes == segRunes <= 8) must be allowed to be corrected
	// when a single span replaces a misheard term without bloat or deletion.
	window := []db.TranscriptSegment{
		{Seq: 0, Text: "太瑞"},
		{Seq: 1, Text: "飞数妙计"},
		{Seq: 2, Text: "不同意"},
		{Seq: 3, Text: "好"},
	}
	edits := []provider.CorrectionEdit{
		{Seq: 0, From: "太瑞", To: "Tauri"},
		{Seq: 1, From: "飞数妙计", To: "飞书妙记"},
		// Bloat rewrite on short utterance must still be rejected.
		{Seq: 2, From: "不同意", To: "我完全同意批准额外的一百万元采购预算方案"},
		// Deleting short utterance must still be rejected.
		{Seq: 3, From: "好", To: ""},
	}
	applied, rejected := ApplySparseCorrections(window, edits)
	if applied[0] != "Tauri" {
		t.Fatalf("short 2-rune utterance not corrected: applied=%+v", applied)
	}
	if applied[1] != "飞书妙记" {
		t.Fatalf("short 4-rune utterance not corrected: applied=%+v", applied)
	}
	if _, ok := applied[2]; ok {
		t.Fatalf("bloat rewrite on seq 2 must be rejected, got %q", applied[2])
	}
	if _, ok := applied[3]; ok {
		t.Fatalf("blank To on seq 3 must be rejected, got %q", applied[3])
	}
	if rejected != 2 {
		t.Fatalf("rejected = %d, want 2", rejected)
	}

	// 2. ContextBefore / toCorrectionLines MUST prefer CorrectedText (EffectiveText) over raw Text.
	prevSegs := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", Text: "我们用太瑞开发桌面端", CorrectedText: "我们用Tauri开发桌面端"},
	}
	lines := toCorrectionLines(prevSegs)
	if len(lines) != 1 || lines[0].Text != "我们用Tauri开发桌面端" {
		t.Fatalf("toCorrectionLines did not use EffectiveText: %+v", lines)
	}
}

func TestBuildAudioCorrectionWindows4MinContiguousAndEmptySkipping(t *testing.T) {
	if AudioCorrectionWindowDuration != 4*time.Minute {
		t.Fatalf("AudioCorrectionWindowDuration = %v, want 4m", AudioCorrectionWindowDuration)
	}
	if got := BuildAudioCorrectionBuckets(nil, 0, 0); got != nil {
		t.Fatalf("empty segments = %+v, want nil", got)
	}

	// 12m30s recording with:
	// - Bucket 0 [0:00..4:00): seq 0 (0:10..0:25), seq 1 straddling boundary (3:58..4:05)
	// - Bucket 1 [4:00..8:00): ZERO segments -> MUST BE SKIPPED!
	// - Bucket 2 [8:00..12:00): seq 2 (8:10..8:20), seq 3 (11:40..11:55)
	// - Bucket 3 [12:00..12:30): seq 4 (12:05..12:20), clamped to assetDurationMs=750_000
	segs := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", StartMs: 10_000, EndMs: 25_000, Text: "开场讨论飞数妙计。"},
		{Seq: 1, SpeakerLabel: "spk_0", StartMs: 238_000, EndMs: 245_000, Text: "这里跨了四分钟边界。"},
		{Seq: 2, SpeakerLabel: "spk_0", StartMs: 490_000, EndMs: 500_000, Text: "[Hard Speech]"},
		{Seq: 3, SpeakerLabel: "[我]", StartMs: 700_000, EndMs: 715_000, Text: "确认接入太瑞框架。"},
		{Seq: 4, SpeakerLabel: "spk_0", StartMs: 725_000, EndMs: 740_000, Text: "最后收尾总结。"},
	}

	wins := BuildAudioCorrectionWindows(segs, 0, 750_000, CorrectionWindowOptions{
		PromptOverhead: provider.CorrectTranscriptRequest{
			SessionTitle: "架构同步",
			Hotwords:     []string{"飞书妙记", "Tauri"},
			SessionGlossary: []provider.GlossaryEntry{
				{From: "太瑞", To: "Tauri"},
			},
		},
	})
	if len(wins) != 3 {
		t.Fatalf("len(wins) = %d, want 3 (bucket 1 empty must be skipped): %+v", len(wins), wins)
	}

	// Window 0: [0, 245_000] (extended to cover straddling seq 1 end)
	if wins[0].AudioStartMs != 0 || wins[0].AudioEndMs != 245_000 {
		t.Fatalf("win[0] audio = [%d, %d], want [0, 245000]", wins[0].AudioStartMs, wins[0].AudioEndMs)
	}
	if len(wins[0].Segments) != 2 || wins[0].Segments[0].Seq != 0 || wins[0].Segments[1].Seq != 1 {
		t.Fatalf("win[0] segments = %+v", wins[0].Segments)
	}
	if len(wins[0].ContextBefore) != 0 || len(wins[0].ContextAfter) != 3 || wins[0].ContextAfter[0].Seq != 2 {
		t.Fatalf("win[0] context mismatch: before=%d after=%d", len(wins[0].ContextBefore), len(wins[0].ContextAfter))
	}

	// Window 1 (Bucket 2): [480_000, 720_000]
	if wins[1].AudioStartMs != 480_000 || wins[1].AudioEndMs != 720_000 {
		t.Fatalf("win[1] audio = [%d, %d], want [480000, 720000]", wins[1].AudioStartMs, wins[1].AudioEndMs)
	}
	if len(wins[1].Segments) != 2 || wins[1].Segments[0].Seq != 2 || wins[1].Segments[1].Seq != 3 {
		t.Fatalf("win[1] segments = %+v", wins[1].Segments)
	}
	if len(wins[1].ContextBefore) != 2 || wins[1].ContextBefore[1].Seq != 1 {
		t.Fatalf("win[1] ContextBefore mismatch: %+v", wins[1].ContextBefore)
	}
	if len(wins[1].ContextAfter) != 1 || wins[1].ContextAfter[0].Seq != 4 {
		t.Fatalf("win[1] ContextAfter mismatch: %+v", wins[1].ContextAfter)
	}
	if len(wins[1].Hotwords) != 2 || len(wins[1].SessionGlossary) != 1 {
		t.Fatalf("win[1] hotwords/glossary not injected: hw=%v gl=%v", wins[1].Hotwords, wins[1].SessionGlossary)
	}

	// Window 2 (Bucket 3): [720_000, 750_000] (clamped to assetDurationMs)
	if wins[2].AudioStartMs != 720_000 || wins[2].AudioEndMs != 750_000 {
		t.Fatalf("win[2] audio = [%d, %d], want [720000, 750000]", wins[2].AudioStartMs, wins[2].AudioEndMs)
	}
	if len(wins[2].Segments) != 1 || wins[2].Segments[0].Seq != 4 {
		t.Fatalf("win[2] segments = %+v", wins[2].Segments)
	}
	if len(wins[2].ContextAfter) != 0 || len(wins[2].ContextBefore) != 4 {
		t.Fatalf("win[2] context mismatch: before=%d after=%d", len(wins[2].ContextBefore), len(wins[2].ContextAfter))
	}

	// Multi-chunk assetOffsetMs shift: chunk 1 starts at 5m (300_000ms) with duration 60s.
	chunkSegs := []db.TranscriptSegment{
		{Seq: 10, SpeakerLabel: "spk_0", StartMs: 305_000, EndMs: 312_000, Text: "第二分片内容。"},
	}
	chunkBuckets := BuildAudioCorrectionBuckets(chunkSegs, 300_000, 60_000)
	if len(chunkBuckets) != 1 || chunkBuckets[0].AudioStartMs != 0 || chunkBuckets[0].AudioEndMs != 60_000 {
		t.Fatalf("multi-chunk bucket = %+v, want [0, 60000]", chunkBuckets)
	}
}

func TestApplySparseCorrectionsHardSpeechAndSpeakerPrefixGuardrails(t *testing.T) {
	window := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", StartMs: 1000, EndMs: 4000, Text: "[Hard Speech]"},
		{Seq: 1, SpeakerLabel: "spk_1", StartMs: 5000, EndMs: 9000, Text: "他刚才说[Hard Speech]就挂了。"},
		{Seq: 2, SpeakerLabel: "spk_0", StartMs: 10000, EndMs: 14000, Text: "[Hard Speech] 然后又 [Hard Speech]"},
		{Seq: 3, SpeakerLabel: "spk_1", StartMs: 15000, EndMs: 19000, Text: "我们接入了飞数妙计并看地址 http://old.local 的状态。"},
		{Seq: 4, SpeakerLabel: "张三", StartMs: 20000, EndMs: 24000, Text: "时间改成九点半处理太瑞框架问题。"},
		{Seq: 5, SpeakerLabel: "spk_0", StartMs: 25000, EndMs: 31000, Text: "[Hard Speech]"},
		{Seq: 6, SpeakerLabel: "spk_1", StartMs: 32000, EndMs: 35000, Text: "确认一下这个方案。"},
		{Seq: 7, SpeakerLabel: "张三", StartMs: 36000, EndMs: 39000, Text: "昨天讨论得非常清楚。"},
	}

	// Finding 2 regression: pure-text mode (audioAttached=false) MUST reject [Hard Speech]
	// placeholder expansion so an LLM without audio cannot invent speech.
	pureApplied, pureRejected := ApplySparseCorrections(window[:2], []provider.CorrectionEdit{
		{Seq: 0, From: "[Hard Speech]", To: "已经布好了"},
		{Seq: 1, From: "[Hard Speech]", To: "已经布好了"},
	})
	if len(pureApplied) != 0 || pureRejected != 2 {
		t.Fatalf("pure-text [Hard Speech] edits must be rejected: applied=%+v rejected=%d", pureApplied, pureRejected)
	}

	englishRestore := "We should restart the deployment now before the release"
	overlongRestore := strings.Repeat("a", maxHardSpeechAudioRestoreRunes+1)

	edits := []provider.CorrectionEdit{
		// Valid standalone [Hard Speech] restoration in audio-grounded mode
		{Seq: 0, From: "[Hard Speech]", To: "已经布好了"},
		// Valid inline [Hard Speech] restoration in audio-grounded mode
		{Seq: 1, From: "[Hard Speech]", To: "已经布好了"},
		// Ambiguous duplicate [Hard Speech] in same segment -> REJECT
		{Seq: 2, From: "[Hard Speech]", To: "不确定"},
		// Adversarial speaker-label prefix injections (colon, colonless, quoted, seq) -> REJECT
		{Seq: 3, From: "飞数妙计", To: "[我]: 飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "spk_0: 飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "c1_spk_0：飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "[seq=3] 飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "[我] 飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "spk_0 飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "\"[我]：飞书妙记\""},
		{Seq: 3, From: "飞数妙计", To: "'[我]': 飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "“[我] 飞书妙记”"},
		{Seq: 3, From: "飞数妙计", To: "[我]飞书妙记"},
		{Seq: 3, From: "飞数妙计", To: "[spk_0]飞书妙记"},
		// Legitimate URL with colon -> ALLOW
		{Seq: 3, From: "http://old.local", To: "https://new.local"},
		// Adversarial named window speaker prefix injection (colon & quoted colon) -> REJECT
		{Seq: 4, From: "太瑞", To: "张三：Tauri"},
		{Seq: 4, From: "太瑞", To: "「张三」：Tauri"},
		// Legitimate time with colon -> ALLOW
		{Seq: 4, From: "九点半", To: "10:30"},
		// Finding 5: English [Hard Speech] > 32 runes within audio restore cap -> ALLOW
		{Seq: 5, From: "[Hard Speech]", To: englishRestore},
		// Overlong [Hard Speech] exceeding 160-rune cap -> REJECT
		{Seq: 0, From: "[Hard Speech]", To: overlongRestore},
		// Finding 3: colonless speaker prefix at segment start -> REJECT
		{Seq: 6, From: "确认", To: "[我] 确认"},
		// Non-colon prose mentioning a speaker name at segment start -> ALLOW (no false positive)
		{Seq: 7, From: "昨天", To: "张三 昨天"},
	}

	applied, confirmed, rejected := applySparseCorrectionsWithGlossary(window, edits, true)

	if applied[0] != "已经布好了" {
		t.Fatalf("applied[0] = %q, want 已经布好了", applied[0])
	}
	if applied[1] != "他刚才说已经布好了就挂了。" {
		t.Fatalf("applied[1] = %q, want 他刚才说已经布好了就挂了。", applied[1])
	}
	if _, ok := applied[2]; ok {
		t.Fatalf("duplicate [Hard Speech] on seq 2 must be rejected, got %q", applied[2])
	}
	if applied[3] != "我们接入了飞数妙计并看地址 https://new.local 的状态。" {
		t.Fatalf("applied[3] = %q", applied[3])
	}
	if applied[4] != "时间改成10:30处理太瑞框架问题。" {
		t.Fatalf("applied[4] = %q", applied[4])
	}
	if applied[5] != englishRestore {
		t.Fatalf("applied[5] = %q, want %q", applied[5], englishRestore)
	}
	if _, ok := applied[6]; ok {
		t.Fatalf("colonless [我] prefix at segment start on seq 6 must be rejected, got %q", applied[6])
	}
	if applied[7] != "张三 昨天讨论得非常清楚。" {
		t.Fatalf("normal prose with speaker name without colon should not be false-positively rejected, got %q", applied[7])
	}
	// Rejected: seq 2 (1) + seq 3 adversarial (11) + seq 4 adversarial (2) + seq 0 overlong (1) + seq 6 (1) = 16.
	if rejected != 16 {
		t.Fatalf("rejected = %d, want 16", rejected)
	}
	// [Hard Speech] MUST NOT pollute SessionGlossary!
	for _, entry := range confirmed {
		if strings.EqualFold(entry.From, "[hard speech]") {
			t.Fatalf("[Hard Speech] must never be recorded in session glossary: %+v", confirmed)
		}
	}
}

func TestApplySparseCorrectionsPureTextRejectsHardSpeechOnLongSegments(t *testing.T) {
	// Segments >= 38 runes stay well below exceedsRewriteLimit for a 13-rune "[Hard Speech]" edit,
	// so pure-text rejection MUST be enforced explicitly rather than by rewrite-ratio accident.
	seg0Text := "甲甲甲甲甲甲[Hard Speech]乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙"
	seg1Text := "今天评审飞数妙计的时候，他说[hard speech]后面再继续核对服务配置和部署指标。"
	if utf8.RuneCountInString(seg0Text) < 38 || utf8.RuneCountInString(seg1Text) < 38 {
		t.Fatalf("test fixture segments must be >= 38 runes: seg0=%d seg1=%d",
			utf8.RuneCountInString(seg0Text), utf8.RuneCountInString(seg1Text))
	}

	window := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 5000, Text: seg0Text},
		{Seq: 1, SpeakerLabel: "spk_1", StartMs: 5000, EndMs: 12000, Text: seg1Text},
		{Seq: 2, SpeakerLabel: "spk_0", StartMs: 12000, EndMs: 18000, Text: "这篇论文讨论的是 Hard Speech 识别边界，以及普通错字飞数妙计的恢复效果。"},
	}

	pureEdits := []provider.CorrectionEdit{
		{Seq: 0, From: "[Hard Speech]", To: "模型编造的话"},
		// Inner/partial substrings overlapping [Hard Speech] must also be rejected in pure-text mode.
		{Seq: 0, From: "Hard Speech", To: "已完成发布"},
		{Seq: 0, From: "[Hard", To: "已完"},
		{Seq: 0, From: "Speech]", To: "成发布"},
		{Seq: 1, From: "[hard speech]", To: "编造的内容"},
		// Wrapping [Hard Speech] with adjacent chars must not bypass the pure-text guard.
		{Seq: 1, From: "说[hard speech]后", To: "说编造内容后"},
		// Unrelated typo in the same long segment must still be allowed.
		{Seq: 1, From: "飞数妙计", To: "飞书妙记"},
		// Non-bracketed prose mentioning "Hard Speech" (not a placeholder) is unaffected.
		{Seq: 2, From: "Hard Speech", To: "Hard-Speech"},
	}

	applied, confirmed, rejected := applySparseCorrectionsWithGlossary(window, pureEdits, false)
	if _, ok := applied[0]; ok {
		t.Fatalf("pure-text mode must reject all [Hard Speech] edits on long segment, got %q", applied[0])
	}
	wantSeg1 := "今天评审飞书妙记的时候，他说[hard speech]后面再继续核对服务配置和部署指标。"
	if applied[1] != wantSeg1 {
		t.Fatalf("applied[1] = %q, want %q", applied[1], wantSeg1)
	}
	wantSeg2 := "这篇论文讨论的是 Hard-Speech 识别边界，以及普通错字飞数妙计的恢复效果。"
	if applied[2] != wantSeg2 {
		t.Fatalf("applied[2] = %q, want %q", applied[2], wantSeg2)
	}
	if rejected != 6 {
		t.Fatalf("rejected = %d, want 6", rejected)
	}
	wantGlossary := []provider.GlossaryEntry{
		{From: "飞数妙计", To: "飞书妙记"},
		{From: "Hard Speech", To: "Hard-Speech"},
	}
	if !slices.Equal(confirmed, wantGlossary) {
		t.Fatalf("pure-text [Hard Speech] must never pollute SessionGlossary; got %+v, want %+v", confirmed, wantGlossary)
	}

	// Audio-grounded mode still permits bounded [Hard Speech] restoration without glossary pollution.
	audioApplied, audioConfirmed, audioRejected := applySparseCorrectionsWithGlossary(window[:1], []provider.CorrectionEdit{
		{Seq: 0, From: "[Hard Speech]", To: "已经完成线上发布"},
	}, true)
	wantAudioSeg0 := "甲甲甲甲甲甲已经完成线上发布乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙"
	if audioApplied[0] != wantAudioSeg0 || audioRejected != 0 {
		t.Fatalf("audio-grounded restore failed: applied=%+v rejected=%d", audioApplied, audioRejected)
	}
	if len(audioConfirmed) != 0 {
		t.Fatalf("audio-grounded [Hard Speech] restore must not pollute SessionGlossary: %+v", audioConfirmed)
	}

	// Even a partial substring touching [Hard Speech] in audio mode must not pollute SessionGlossary.
	_, partialAudioConfirmed, _ := applySparseCorrectionsWithGlossary(window[:1], []provider.CorrectionEdit{
		{Seq: 0, From: "Hard Speech", To: "已完成发布"},
	}, true)
	if len(partialAudioConfirmed) != 0 {
		t.Fatalf("partial edit touching [Hard Speech] must not pollute SessionGlossary: %+v", partialAudioConfirmed)
	}
}

func TestApplySparseCorrectionsUnintelligibleSpeechGuardrailsAndProperty(t *testing.T) {
	seg0Text := "甲甲甲甲甲甲[Unintelligible Speech]乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙"
	seg1Text := "今天使用 MLX VibeVoice 转写飞数妙计的时候，中间有一句[unintelligible speech]需要结合原声复核参数设置与采样指标。"
	window := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 5000, Text: seg0Text},
		{Seq: 1, SpeakerLabel: "spk_1", StartMs: 5000, EndMs: 12000, Text: seg1Text},
		{Seq: 2, SpeakerLabel: "spk_0", StartMs: 12000, EndMs: 18000, Text: "[Unintelligible Speech] 然后又 [Unintelligible Speech]"},
		{Seq: 3, SpeakerLabel: "spk_0", StartMs: 18000, EndMs: 24000, Text: "英文技术文档里专门提到 Unintelligible Speech 的输出约定、段落时间轴保留策略以及后续多模态音频校准的回退边界说明。"},
	}

	// 1. Pure-text mode (audioAttached=false) MUST block full, padded, inner, and overlapping edits.
	pureEdits := []provider.CorrectionEdit{
		{Seq: 0, From: "[Unintelligible Speech]", To: "模型幻觉补全"},
		{Seq: 0, From: "Unintelligible Speech", To: "模型幻觉补全"},
		{Seq: 0, From: "[Unintel", To: "幻觉"},
		{Seq: 0, From: "Speech]", To: "补全"},
		{Seq: 1, From: "[unintelligible speech]", To: "幻觉内容"},
		{Seq: 1, From: "一句[unintelligible speech]需", To: "一句幻觉内容需"},
		{Seq: 1, From: "飞数妙计", To: "飞书妙记"},
		{Seq: 3, From: "Unintelligible Speech", To: "Unintelligible-Speech"},
	}
	pureApplied, pureConfirmed, pureRejected := applySparseCorrectionsWithGlossary(window, pureEdits, false)
	if _, ok := pureApplied[0]; ok {
		t.Fatalf("pure-text mode must reject [Unintelligible Speech] edit on seq 0, got %q", pureApplied[0])
	}
	if pureApplied[1] != "今天使用 MLX VibeVoice 转写飞书妙记的时候，中间有一句[unintelligible speech]需要结合原声复核参数设置与采样指标。" {
		t.Fatalf("pureApplied[1] = %q, expected typo fixed while [unintelligible speech] preserved", pureApplied[1])
	}
	if pureRejected != 6 {
		t.Fatalf("pureRejected = %d, want 6", pureRejected)
	}
	wantGlossary := []provider.GlossaryEntry{
		{From: "飞数妙计", To: "飞书妙记"},
		{From: "Unintelligible Speech", To: "Unintelligible-Speech"},
	}
	if !slices.Equal(pureConfirmed, wantGlossary) {
		t.Fatalf("pureConfirmed = %+v, want %+v", pureConfirmed, wantGlossary)
	}

	// 2. Audio-grounded mode (audioAttached=true) allows bounded restoration up to 160 runes,
	// rejects >160 runes and duplicate occurrences, and never pollutes SessionGlossary.
	longAudioRestore := strings.Repeat("原声听清", 30) // 120 runes (>32 normal cap, <=160 restore cap)
	overlongRestore := strings.Repeat("超", maxHardSpeechAudioRestoreRunes+1)
	audioApplied, audioConfirmed, audioRejected := applySparseCorrectionsWithGlossary(window, []provider.CorrectionEdit{
		{Seq: 0, From: "[Unintelligible Speech]", To: longAudioRestore},
		{Seq: 1, From: "[unintelligible speech]", To: "采样率是二十四千赫兹"},
		{Seq: 2, From: "[Unintelligible Speech]", To: "歧义重复占位符"},
		{Seq: 0, From: "[Unintelligible Speech]", To: overlongRestore},
	}, true)
	if audioApplied[0] != "甲甲甲甲甲甲"+longAudioRestore+"乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙乙" {
		t.Fatalf("unexpected audioApplied[0]: %q", audioApplied[0])
	}
	if audioApplied[1] != "今天使用 MLX VibeVoice 转写飞数妙计的时候，中间有一句采样率是二十四千赫兹需要结合原声复核参数设置与采样指标。" {
		t.Fatalf("unexpected audioApplied[1]: %q", audioApplied[1])
	}
	if _, ok := audioApplied[2]; ok {
		t.Fatalf("duplicate [Unintelligible Speech] in seq 2 must be rejected, got %q", audioApplied[2])
	}
	if audioRejected != 2 {
		t.Fatalf("audioRejected = %d, want 2", audioRejected)
	}
	if len(audioConfirmed) != 0 {
		t.Fatalf("[Unintelligible Speech] restore must never enter SessionGlossary: %+v", audioConfirmed)
	}

	// 3. Randomized property check across all case variants and overlap attack modes.
	rng := rand.New(rand.NewPCG(20261230, 117))
	placeholders := []string{
		"[Hard Speech]", "[hard speech]", "[HARD SPEECH]",
		"[Unintelligible Speech]", "[unintelligible speech]", "[UNINTELLIGIBLE SPEECH]", "[UnInTeLlIgIbLe SpEeCh]",
	}
	for trial := range 400 {
		prefixLen := 12 + rng.IntN(16)
		suffixLen := 12 + rng.IntN(16)
		ph := placeholders[rng.IntN(len(placeholders))]
		segText := strings.Repeat("甲", prefixLen) + " " + ph + " " + strings.Repeat("乙", suffixLen)
		win := []db.TranscriptSegment{{ID: 1, Seq: 0, SpeakerLabel: "spk_0", StartMs: 1000, EndMs: 5000, Text: segText}}

		var from string
		switch trial % 7 {
		case 0:
			from = ph
		case 1:
			from = " " + ph + " "
		case 2:
			from = "甲 " + ph + " 乙"
		case 3:
			from = ph[1 : len(ph)-1]
		case 4:
			from = ph[:6]
		case 5:
			from = ph[len(ph)-6:]
		case 6:
			from = "甲 " + ph[:5]
		}
		applied, confirmed, rejected := applySparseCorrectionsWithGlossary(win, []provider.CorrectionEdit{
			{Seq: 0, From: from, To: "模型幻觉"},
		}, false)
		if len(applied) != 0 || len(confirmed) != 0 || rejected != 1 {
			t.Fatalf("trial %d (ph=%q from=%q): pure-text mode accepted protected placeholder edit! applied=%+v confirmed=%+v rejected=%d",
				trial, ph, from, applied, confirmed, rejected)
		}
	}
}
