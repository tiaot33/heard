package dedup

import (
	"slices"
	"testing"
)

func TestAnalyzeDualTrackEchoRemovesSpeakerphoneBleedAndPreservesRealSpeech(t *testing.T) {
	right := []Segment{
		{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 5000, Text: "大家下午好，我们今天先同步一下服务端性能优化的进展。"},
		{ID: 2, SpeakerLabel: "spk_1", Channel: "right", StartMs: 6000, EndMs: 10500, Text: "这边已经完成了单文件数据库的读写分离改造。"},
		{ID: 3, SpeakerLabel: "spk_0", Channel: "right", StartMs: 12000, EndMs: 16000, Text: "另外下周我们需要把测试环境的压测报告补齐。"},
		{ID: 4, SpeakerLabel: "spk_1", Channel: "right", StartMs: 20000, EndMs: 24000, Text: "没问题，我们明天上午把详细数据发到群里。"},
	}

	left := []Segment{
		// Exact echo with slight +250ms acoustic lag -> should be removed
		{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1250, EndMs: 5200, Text: "大家下午好，我们今天先同步一下服务端性能优化的进展"},
		// Real overlapping user speech with completely different words -> MUST be preserved
		{ID: 11, SpeakerLabel: "[我]", Channel: "left", StartMs: 6200, EndMs: 9500, Text: "我补充一点，客户端录制模块也要同步验证蓝牙切换场景。"},
		// Echo with minor ASR typo & +400ms lag -> should be removed
		{ID: 12, SpeakerLabel: "[我]", Channel: "left", StartMs: 12400, EndMs: 16300, Text: "另外下周我们需要把测试环境的压侧报告补齐。"},
		// Echo with +180ms lag -> should be removed
		{ID: 13, SpeakerLabel: "[我]", Channel: "left", StartMs: 20180, EndMs: 24150, Text: "没问题我们明天上午把详细数据发到群里"},
		// Real non-overlapping user speech -> MUST be preserved
		{ID: 14, SpeakerLabel: "[我]", Channel: "left", StartMs: 26000, EndMs: 30000, Text: "好的，那今天就先到这里，大家辛苦了。"},
	}

	res := AnalyzeDualTrackEcho(left, right, DefaultEchoOptions())

	if res.TotalLeftSegments != 5 {
		t.Fatalf("TotalLeftSegments = %d, want 5", res.TotalLeftSegments)
	}
	if res.EchoSegmentsRemoved != 3 {
		t.Fatalf("EchoSegmentsRemoved = %d, want 3 (removed=%v)", res.EchoSegmentsRemoved, res.RemovedLeftIndices)
	}
	wantRemoved := []int{0, 2, 3}
	if !slices.Equal(res.RemovedLeftIndices, wantRemoved) {
		t.Fatalf("RemovedLeftIndices = %v, want %v", res.RemovedLeftIndices, wantRemoved)
	}
	if !res.EchoDetected {
		t.Fatalf("expected EchoDetected=true for 3 removed echo segments (ratio=%.3f)", res.EchoBleedRatio)
	}
	if res.EchoBleedRatio < 0.59 || res.EchoBleedRatio > 0.61 {
		t.Fatalf("EchoBleedRatio = %.4f, want ~0.6", res.EchoBleedRatio)
	}
}

func TestAnalyzeDualTrackEchoPreservesLaterUserRepetitionAndShortBackchannels(t *testing.T) {
	right := []Segment{
		{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 5000, Text: "我们必须在本周五之前完成热备份功能上线。"},
		{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 6000, EndMs: 8000, Text: "好的没问题。"},
	}

	left := []Segment{
		// Short 2-char backchannel overlapping remote -> MUST NOT be removed
		{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 6300, EndMs: 7000, Text: "好的"},
		// User intentionally repeats remote's phrase 15 seconds later -> outside acoustic lag window -> MUST NOT be removed
		{ID: 11, SpeakerLabel: "[我]", Channel: "left", StartMs: 20000, EndMs: 24000, Text: "我们必须在本周五之前完成热备份功能上线。"},
	}

	res := AnalyzeDualTrackEcho(left, right, DefaultEchoOptions())
	if res.EchoSegmentsRemoved != 0 {
		t.Fatalf("expected 0 removed segments, got %d (%v)", res.EchoSegmentsRemoved, res.RemovedLeftIndices)
	}
	if res.EchoDetected {
		t.Fatalf("expected EchoDetected=false")
	}
}

func TestAnalyzeDualTrackEchoHandlesMergedRemoteEchoAndEnglish(t *testing.T) {
	right := []Segment{
		{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 3500, Text: "Let us finalize the deployment architecture today"},
		{ID: 2, SpeakerLabel: "spk_1", Channel: "right", StartMs: 3800, EndMs: 6200, Text: "and verify the SQLite hot backup script."},
	}
	left := []Segment{
		// Single left echo segment spanning two adjacent right segments across speaker switch
		{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1200, EndMs: 6500, Text: "Let us finalize the deployment architecture today and verify the SQLite hot backup script"},
	}

	res := AnalyzeDualTrackEcho(left, right, DefaultEchoOptions())
	if res.EchoSegmentsRemoved != 1 {
		t.Fatalf("EchoSegmentsRemoved = %d, want 1", res.EchoSegmentsRemoved)
	}
	if !slices.Equal(res.RemovedLeftIndices, []int{0}) {
		t.Fatalf("RemovedLeftIndices = %v, want [0]", res.RemovedLeftIndices)
	}
}

func TestAnalyzeDualTrackEchoPreservesPartialMixedSegment(t *testing.T) {
	right := []Segment{
		{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 4000, Text: "今天会议议程先看第一项。"},
	}
	left := []Segment{
		// Only a small fraction echoes right; majority is genuine user content -> preserve
		{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1200, EndMs: 8000, Text: "先看第一项，但我觉得我们应该把第二项关于存储瘦身和高并发备份的方案提前讨论完。"},
	}

	res := AnalyzeDualTrackEcho(left, right, DefaultEchoOptions())
	if res.EchoSegmentsRemoved != 0 {
		t.Fatalf("expected partial mixed segment to be preserved, got removed=%d", res.EchoSegmentsRemoved)
	}
}

func TestAnalyzeDualTrackEchoPreservesMixedObjectionNegationAndNonOverlappingReply(t *testing.T) {
	tests := []struct {
		name  string
		right []Segment
		left  []Segment
	}{
		{
			name: "echo_plus_local_objection_same_window",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 6000, Text: "今天我们要把服务端存储清理方案上线到生产环境"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1200, EndMs: 6500, Text: "今天我们要把服务端存储清理方案上线到生产环境，但我坚决反对"},
			},
		},
		{
			name: "negative_correction_short",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 3000, Text: "一定要完成"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1150, EndMs: 3150, Text: "一定不要完成"},
			},
		},
		{
			name: "negative_correction_long_chinese",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 5000, Text: "我们今天下午三点之前一定要完成这个版本上线"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1150, EndMs: 5150, Text: "我们今天下午三点之前一定不要完成这个版本上线"},
			},
		},
		{
			name: "negative_correction_english_contraction",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 4500, Text: "We can deploy the SQLite hot backup script today"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1200, EndMs: 4700, Text: "We can't deploy the SQLite hot backup script today"},
			},
		},
		{
			name: "negative_correction_english_not",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 4500, Text: "We will ship the storage pruning change tonight"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1200, EndMs: 4700, Text: "We will not ship the storage pruning change tonight"},
			},
		},
		{
			name: "reply_after_remote_stops",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 6000, EndMs: 8000, Text: "好的没问题"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 8100, EndMs: 9500, Text: "好的没问题"},
			},
		},
		{
			name: "brief_barge_in_reply_low_overlap",
			right: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 6000, EndMs: 8000, Text: "好的没问题"},
			},
			left: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 7800, EndMs: 9500, Text: "好的没问题"},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeDualTrackEcho(tc.left, tc.right, DefaultEchoOptions())
			if res.EchoSegmentsRemoved != 0 {
				t.Fatalf("expected left speech to be preserved, got EchoSegmentsRemoved=%d (indices=%v)",
					res.EchoSegmentsRemoved, res.RemovedLeftIndices)
			}
		})
	}
}

func TestAnalyzeDualTrackEchoStillRemovesTrueEchoWithSharedNegation(t *testing.T) {
	right := []Segment{
		{ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 1000, EndMs: 5000, Text: "大家不要着急，下周把压测报告补齐。"},
	}
	left := []Segment{
		{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 1200, EndMs: 5200, Text: "大家不要着急，下周把压侧报告补齐。"},
	}
	res := AnalyzeDualTrackEcho(left, right, DefaultEchoOptions())
	if res.EchoSegmentsRemoved != 1 {
		t.Fatalf("expected true echo with shared negation and 1-char typo to be removed, got %d", res.EchoSegmentsRemoved)
	}
}
