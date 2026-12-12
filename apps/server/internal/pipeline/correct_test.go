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

func TestBuildCorrectionWindows(t *testing.T) {
	if got := BuildCorrectionWindows(nil, 40, 2); got != nil {
		t.Fatalf("empty segments = %+v, want nil", got)
	}

	segs := make([]db.TranscriptSegment, 95)
	for i := range segs {
		segs[i] = db.TranscriptSegment{Seq: i, SpeakerLabel: "spk_0", Text: fmt.Sprintf("第 %d 句内容。", i)}
	}

	wins := BuildCorrectionWindows(segs, 0, -1)
	if len(wins) != 3 {
		t.Fatalf("len(wins) = %d, want 3", len(wins))
	}
	if len(wins[0].ContextBefore) != 0 || len(wins[0].Segments) != 40 || len(wins[0].ContextAfter) != 2 {
		t.Fatalf("win[0] sizes = (%d, %d, %d), want (0, 40, 2)", len(wins[0].ContextBefore), len(wins[0].Segments), len(wins[0].ContextAfter))
	}
	if wins[0].ContextAfter[0].Seq != 40 || wins[0].ContextAfter[1].Seq != 41 {
		t.Fatalf("win[0] context after seqs = (%d, %d), want (40, 41)", wins[0].ContextAfter[0].Seq, wins[0].ContextAfter[1].Seq)
	}
	if len(wins[1].ContextBefore) != 2 || len(wins[1].Segments) != 40 || len(wins[1].ContextAfter) != 2 {
		t.Fatalf("win[1] sizes = (%d, %d, %d), want (2, 40, 2)", len(wins[1].ContextBefore), len(wins[1].Segments), len(wins[1].ContextAfter))
	}
	if wins[1].ContextBefore[0].Seq != 38 || wins[1].ContextBefore[1].Seq != 39 {
		t.Fatalf("win[1] context before seqs = (%d, %d), want (38, 39)", wins[1].ContextBefore[0].Seq, wins[1].ContextBefore[1].Seq)
	}
	if len(wins[2].ContextBefore) != 2 || len(wins[2].Segments) != 15 || len(wins[2].ContextAfter) != 0 {
		t.Fatalf("win[2] sizes = (%d, %d, %d), want (2, 15, 0)", len(wins[2].ContextBefore), len(wins[2].Segments), len(wins[2].ContextAfter))
	}

	noCtx := BuildCorrectionWindows(segs[:10], 5, 0)
	if len(noCtx) != 2 || len(noCtx[0].ContextAfter) != 0 || len(noCtx[1].ContextBefore) != 0 {
		t.Fatalf("zero contextSize should produce empty context slices: %+v", noCtx)
	}
}

func TestApplySparseCorrectionsValidation(t *testing.T) {
	window := []db.TranscriptSegment{
		{Seq: 10, Text: "我们今天评审飞数妙计和太瑞的桌面架构方案。"},
		{Seq: 11, Text: "这个方案里太瑞出现一次，太瑞又出现了一次，无法唯一定位。"},
		{Seq: 12, Text: "原文包含重复字母aaa用来测试重叠匹配。"},
		{Seq: 13, Text: "这是一段超过十二个字用来验证防改写上限的正常会议逐字稿。"},
		{Seq: 14, Text: "太瑞框架"},
		{Seq: 15, Text: "前段飞数妙计要修，后段重叠区域ABCD用来测试冲突过滤。"},
		{Seq: 16, Text: "删除整句"},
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
		// Ambiguous duplicate occurrence
		{Seq: 11, From: "太瑞", To: "Tauri"},
		// Overlapping self-match ambiguity ("aa" appears twice in "aaa")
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
	if got := applied[14]; got != "Tauri框架" {
		t.Fatalf("applied[14] = %q, want Tauri框架", got)
	}
	if got := applied[15]; got != "前段飞书妙记要修，后段重叠区域ABCD用来测试冲突过滤。" {
		t.Fatalf("applied[15] = %q", got)
	}
	if len(applied) != 3 {
		t.Fatalf("len(applied) = %d, want 3: %+v", len(applied), applied)
	}
	// Total edits: 18; accepted: 4 (2 on seq 10, 1 on seq 14, 1 on seq 15); rejected: 14.
	if rejected != 14 {
		t.Fatalf("rejected = %d, want 14", rejected)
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

	windows := BuildCorrectionWindows(segs, DefaultCorrectionWindowSize, DefaultCorrectionContextSize)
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
		windows := BuildCorrectionWindows(segs, DefaultCorrectionWindowSize, DefaultCorrectionContextSize)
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
	windows := BuildCorrectionWindows(segs, DefaultCorrectionWindowSize, DefaultCorrectionContextSize)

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
