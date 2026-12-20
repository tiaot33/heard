package pipeline

import (
	json "encoding/json/v2"
	"fmt"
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

	applied, confirmed, rejected := applySparseCorrectionsWithGlossary(window, edits)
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
