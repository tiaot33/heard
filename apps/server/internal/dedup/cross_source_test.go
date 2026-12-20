package dedup

import (
	"testing"
	"time"
)

func TestResolveNonDualDuplicatesOrderIndependentPlaudAndAnker(t *testing.T) {
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	plaud := CrossSourceCandidate{
		Input: SessionInput{
			SessionID: "sess-plaud",
			StartedAt: base,
			EndedAt:   base.Add(10 * time.Minute),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2_000, EndMs: 12_000, Text: "今天我们重点对齐个人语音记忆系统的离线录音豆跨源去重策略。"},
				{ID: 2, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 14_000, EndMs: 26_000, Text: "好的，当 Plaud 和安克录音豆同时录到同一场线下讨论时，需要自动择优保留主会话。"},
				{ID: 3, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 28_000, EndMs: 40_000, Text: "并且必须保持人工取消折叠的能力，确保不会误删用户原始逐字稿。"},
			},
		},
		DurationMs:       10 * 60 * 1000,
		TimestampTrusted: true,
	}

	// Anker has slightly shorter transcript and +45s clock offset
	anker := CrossSourceCandidate{
		Input: SessionInput{
			SessionID: "sess-anker",
			StartedAt: base.Add(45 * time.Second),
			EndedAt:   base.Add(9*time.Minute + 45*time.Second),
			Segments: []Segment{
				{ID: 11, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2_000, EndMs: 12_000, Text: "今天我们重点对齐个人语音记忆系统的离线录音豆跨源去重策略"},
				{ID: 12, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 14_000, EndMs: 26_000, Text: "好的，当 Plaud 和安克录音豆同时录到同一场线下讨论时，需要自动择优保留主会话"},
			},
		},
		DurationMs:       9 * 60 * 1000,
		TimestampTrusted: true,
	}

	// Order 1: Plaud first
	folded1 := ResolveNonDualDuplicates([]CrossSourceCandidate{plaud, anker}, DefaultOptions())
	if folded1["sess-anker"] != "sess-plaud" || len(folded1) != 1 {
		t.Fatalf("order1 folded = %v, want {sess-anker: sess-plaud}", folded1)
	}

	// Order 2: Anker first -> MUST converge identically
	folded2 := ResolveNonDualDuplicates([]CrossSourceCandidate{anker, plaud}, DefaultOptions())
	if folded2["sess-anker"] != "sess-plaud" || len(folded2) != 1 {
		t.Fatalf("order2 folded = %v, want {sess-anker: sess-plaud}", folded2)
	}
}

func TestResolveNonDualDuplicatesDistinctConversationsNotFolded(t *testing.T) {
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	sessA := CrossSourceCandidate{
		Input: SessionInput{
			SessionID: "sess-a",
			StartedAt: base,
			EndedAt:   base.Add(10 * time.Minute),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 1_000, EndMs: 10_000, Text: "我们在讨论前端设计系统和按钮色彩规范的调整细节。"},
				{ID: 2, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 12_000, EndMs: 22_000, Text: "导航栏和弹窗组件统一使用柔和圆角并降低视觉噪声。"},
			},
		},
		DurationMs:       10 * 60 * 1000,
		TimestampTrusted: true,
	}
	sessB := CrossSourceCandidate{
		Input: SessionInput{
			SessionID: "sess-b",
			StartedAt: base,
			EndedAt:   base.Add(10 * time.Minute),
			Segments: []Segment{
				{ID: 11, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 1_000, EndMs: 10_000, Text: "今晚去超市买牛奶、苹果、鸡蛋和全麦吐司做明天早餐。"},
				{ID: 12, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 12_000, EndMs: 22_000, Text: "顺便记得去快递驿站取一下刚到的咖啡豆包裹。"},
			},
		},
		DurationMs:       10 * 60 * 1000,
		TimestampTrusted: true,
	}

	folded := ResolveNonDualDuplicates([]CrossSourceCandidate{sessA, sessB}, DefaultOptions())
	if len(folded) != 0 {
		t.Fatalf("expected distinct conversations not folded, got %v", folded)
	}
}

func TestResolveNonDualDuplicatesThreeCopiesNoChaining(t *testing.T) {
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	segs := []Segment{
		{ID: 1, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2_000, EndMs: 12_000, Text: "今天我们评审存储瘦身方案与 SQLite 在线热备份策略。"},
		{ID: 2, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 14_000, EndMs: 25_000, Text: "归档音频清理后仍需完整保留逐字稿与语义向量索引。"},
	}

	c1 := CrossSourceCandidate{
		Input:            SessionInput{SessionID: "sess-1", StartedAt: base, EndedAt: base.Add(10 * time.Minute), Segments: segs},
		DurationMs:       10 * 60 * 1000,
		TimestampTrusted: true,
	}
	c2 := CrossSourceCandidate{
		Input:            SessionInput{SessionID: "sess-2", StartedAt: base, EndedAt: base.Add(8 * time.Minute), Segments: segs},
		DurationMs:       8 * 60 * 1000,
		TimestampTrusted: true,
	}
	c3 := CrossSourceCandidate{
		Input:            SessionInput{SessionID: "sess-3", StartedAt: base, EndedAt: base.Add(6 * time.Minute), Segments: segs},
		DurationMs:       6 * 60 * 1000,
		TimestampTrusted: true,
	}

	folded := ResolveNonDualDuplicates([]CrossSourceCandidate{c3, c1, c2}, DefaultOptions())
	if folded["sess-2"] != "sess-1" || folded["sess-3"] != "sess-1" || len(folded) != 2 {
		t.Fatalf("expected flat folding into sess-1, got %v", folded)
	}
}
