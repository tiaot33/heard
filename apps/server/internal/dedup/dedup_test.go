package dedup

import (
	"math"
	"testing"
	"time"
)

func TestAnalyzeExactAndClockSkewedOverlap_HeadphoneAndSpeakerphone(t *testing.T) {
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-1",
		StartedAt: base,
		EndedAt:   base.Add(20 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 18_000, Text: "我们今天先把数据库索引和语音去重方案敲定一下。"},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 22_000, EndMs: 32_000, Text: "好的，我觉得用转写后文本锚点加时间偏移会稳很多。"},
			{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 36_000, EndMs: 46_000, Text: "对，尤其是蓝牙耳机和录音豆时钟经常有两三分钟偏差。"},
			{ID: 4, SpeakerLabel: "spk_0", Channel: "right", StartMs: 50_000, EndMs: 60_000, Text: "那我们上线前把单元测试和并发竞态测试都补全。"},
		},
	}

	cases := []struct {
		name      string
		clockSkew time.Duration
		headphone bool
	}{
		{name: "exact_speakerphone", clockSkew: 0, headphone: false},
		{name: "plus_3m_speakerphone", clockSkew: 3 * time.Minute, headphone: false},
		{name: "minus_3m_headphone_left_only", clockSkew: -3 * time.Minute, headphone: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var extSegs []Segment
			if tc.headphone {
				extSegs = []Segment{
					{ID: 101, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 10_000, EndMs: 18_000, Text: "我们今天先把数据库索引和语音去重方案敲定一下。"},
					{ID: 102, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 36_000, EndMs: 46_000, Text: "对，尤其是蓝牙耳机和录音豆时钟经常有两三分钟偏差。"},
				}
			} else {
				extSegs = []Segment{
					{ID: 101, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 10_000, EndMs: 18_000, Text: "我们今天先把数据库索引和语音去重方案敲定一下。"},
					{ID: 102, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 22_000, EndMs: 32_000, Text: "好的，我觉得用转写后文本锚点加时间偏移会稳很多。"},
					{ID: 103, SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 36_000, EndMs: 46_000, Text: "对，尤其是蓝牙耳机和录音豆时钟经常有两三分钟偏差。"},
					{ID: 104, SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 50_000, EndMs: 60_000, Text: "那我们上线前把单元测试和并发竞态测试都补全。"},
				}
			}

			ext := SessionInput{
				SessionID: "bean-1",
				StartedAt: base.Add(tc.clockSkew),
				EndedAt:   base.Add(tc.clockSkew + 20*time.Minute),
				Segments:  extSegs,
			}

			res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
			if !res.IsDuplicate {
				t.Fatalf("expected IsDuplicate=true, got %+v", res)
			}
			if res.PrimaryDualSessionID != "dual-1" {
				t.Fatalf("PrimaryDualSessionID = %q, want dual-1", res.PrimaryDualSessionID)
			}
			wantOffsetMs := tc.clockSkew.Milliseconds()
			if math.Abs(float64(res.OffsetMs-wantOffsetMs)) > 2000 {
				t.Fatalf("OffsetMs = %d, want ~%d (±2000ms)", res.OffsetMs, wantOffsetMs)
			}
			if res.CoverageRatio < 0.99 || res.UncoveredChars != 0 {
				t.Fatalf("expected full coverage, got ratio=%.3f uncovered=%d", res.CoverageRatio, res.UncoveredChars)
			}
		})
	}
}

func TestAnalyzeASRTyposPunctuationSentenceSplitsAndMixedChineseEnglish(t *testing.T) {
	base := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)

	// Dual ASR merged two sentences into one segment and used different punctuation/casing.
	dual := SessionInput{
		SessionID: "dual-asr",
		StartedAt: base,
		EndedAt:   base.Add(10 * time.Minute),
		Segments: []Segment{
			{
				ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 20_000,
				Text: "我们这次在 Kubernetes 集群里部署 SQLite WAL 模式，并且把 OpenAI Whisper API 的超时时间调到三十秒。",
			},
			{
				ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 22_000, EndMs: 36_000,
				Text: "明白，回头我把 GitHub PR #46 里的 MCP Schema 也一起更新一下。",
			},
		},
	}

	// External bean ASR split sentences differently, introduced minor homophone/spelling typos, and shifted +90s.
	ext := SessionInput{
		SessionID: "bean-asr",
		StartedAt: base.Add(90 * time.Second),
		EndedAt:   base.Add(11*time.Minute + 30*time.Second),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 10_000, Text: "我们这次在kubernets集群里部署sqlite wal模式"},
			{ID: 11, SpeakerLabel: "spk_0", StartMs: 10_500, EndMs: 19_500, Text: "并且把openai whisper api的超时间调到30秒"},
			{ID: 12, SpeakerLabel: "spk_1", StartMs: 22_500, EndMs: 35_000, Text: "明白回头我把github pr46里的mcp schema也一起更新一下"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if !res.IsDuplicate || res.PrimaryDualSessionID != "dual-asr" {
		t.Fatalf("expected duplicate despite typos/splits/casing, got %+v", res)
	}
	if math.Abs(float64(res.OffsetMs-90_000)) > 4000 {
		t.Fatalf("OffsetMs = %d, want ~90000", res.OffsetMs)
	}
}

func TestAnalyzeMeetingPlusPostMeetingOfflineChatNotFolded(t *testing.T) {
	base := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-meeting",
		StartedAt: base,
		EndedAt:   base.Add(30 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 25_000, Text: "今天季度评审我们重点看一下搜索延迟和内存占用指标。"},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 30_000, EndMs: 45_000, Text: "目前全量索引内存控制在四十兆以内，平均查询耗时十二毫秒。"},
			{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 50_000, EndMs: 65_000, Text: "非常好，那线上会议部分就先到这里，大家辛苦了。"},
		},
	}

	// Bean recorded the whole meeting PLUS an offline corridor conversation afterward.
	ext := SessionInput{
		SessionID: "bean-with-afterchat",
		StartedAt: base,
		EndedAt:   base.Add(40 * time.Minute),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 25_000, Text: "今天季度评审我们重点看一下搜索延迟和内存占用指标。"},
			{ID: 11, SpeakerLabel: "spk_1", StartMs: 30_000, EndMs: 45_000, Text: "目前全量索引内存控制在四十兆以内，平均查询耗时十二毫秒。"},
			{ID: 12, SpeakerLabel: "spk_0", StartMs: 50_000, EndMs: 65_000, Text: "非常好，那线上会议部分就先到这里，大家辛苦了。"},
			{ID: 13, SpeakerLabel: "spk_0", StartMs: 120_000, EndMs: 145_000, Text: "对了走出会议室单独跟你说一下，下个月客户现场交付的预算还需要重新核对。"},
			{ID: 14, SpeakerLabel: "spk_2", StartMs: 150_000, EndMs: 175_000, Text: "没问题，我下午把详细的报价拆分表和差旅清单整理好发到你邮箱里。"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if res.IsDuplicate {
		t.Fatalf("expected meeting + post-meeting offline chat NOT to fold, got %+v", res)
	}
	if res.MaxContiguousUncoveredChars <= 50 {
		t.Fatalf("expected large contiguous uncovered tail > 50 chars, got %d", res.MaxContiguousUncoveredChars)
	}
}

func TestAnalyzeTwoBackToBackDualMeetingsUnionCoverageFoldsToPrimary(t *testing.T) {
	base := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)

	dual1 := SessionInput{
		SessionID: "dual-first",
		StartedAt: base,
		EndedAt:   base.Add(5 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 20_000, Text: "第一场站会我们先同步前端发布进度和回归测试结果。"},
		},
	}

	dual2 := SessionInput{
		SessionID: "dual-second",
		StartedAt: base.Add(6 * time.Minute),
		EndedAt:   base.Add(15 * time.Minute),
		Segments: []Segment{
			{ID: 11, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 25_000, Text: "第二场架构评审我们讨论离线语音豆同步状态机和断点续传逻辑。"},
			{ID: 12, SpeakerLabel: "spk_0", Channel: "right", StartMs: 30_000, EndMs: 45_000, Text: "赞成，断点续传还要保证游标推进严格在落盘之后执行避免丢数据。"},
		},
	}

	// One continuous bean episode spans both back-to-back desktop meetings (with +45s clock skew).
	ext := SessionInput{
		SessionID: "bean-continuous",
		StartedAt: base.Add(45 * time.Second),
		EndedAt:   base.Add(15*time.Minute + 45*time.Second),
		Segments: []Segment{
			{ID: 100, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 20_000, Text: "第一场站会我们先同步前端发布进度和回归测试结果。"},
			{ID: 101, SpeakerLabel: "spk_0", StartMs: 370_000, EndMs: 385_000, Text: "第二场架构评审我们讨论离线语音豆同步状态机和断点续传逻辑。"},
			{ID: 102, SpeakerLabel: "spk_1", StartMs: 390_000, EndMs: 405_000, Text: "赞成，断点续传还要保证游标推进严格在落盘之后执行避免丢数据。"},
		},
	}

	res := Analyze(ext, []SessionInput{dual1, dual2}, DefaultOptions())
	if !res.IsDuplicate {
		t.Fatalf("expected union coverage across two dual meetings to fold, got %+v", res)
	}
	if res.PrimaryDualSessionID != "dual-second" {
		t.Fatalf("PrimaryDualSessionID = %q, want dual-second (largest covered chars)", res.PrimaryDualSessionID)
	}
	if len(res.DualMatches) != 2 {
		t.Fatalf("len(DualMatches) = %d, want 2: %+v", len(res.DualMatches), res.DualMatches)
	}
}

func TestAnalyzeShortBackchannelOnlyDoesNotFalselyFold(t *testing.T) {
	base := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-normal",
		StartedAt: base,
		EndedAt:   base.Add(10 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 12_000, Text: "嗯，好的，没问题，我们按计划推进。"},
		},
	}

	ext := SessionInput{
		SessionID: "bean-backchannel",
		StartedAt: base,
		EndedAt:   base.Add(20 * time.Second),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 6_000, Text: "嗯。"},
			{ID: 11, SpeakerLabel: "spk_0", StartMs: 7_000, EndMs: 8_500, Text: "好的！"},
			{ID: 12, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 11_000, Text: "行"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if res.IsDuplicate {
		t.Fatalf("expected backchannel-only recording NOT to fold, got %+v", res)
	}
	if res.TotalEffectiveChars != 0 {
		t.Fatalf("TotalEffectiveChars = %d, want 0 (tiny <=2 rune fillers skipped)", res.TotalEffectiveChars)
	}
}

func TestAnalyzeDesktopRightTrackMutedFailurePreservesBeanRecording(t *testing.T) {
	base := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)

	// Desktop only captured [我] because system loopback silently muted remote audio.
	dual := SessionInput{
		SessionID: "dual-muted-right",
		StartedAt: base,
		EndedAt:   base.Add(15 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 20_000, Text: "请帮我介绍一下你们这边的核心交付时间表。"},
			{ID: 2, SpeakerLabel: "[我]", Channel: "left", StartMs: 80_000, EndMs: 90_000, Text: "收到，那我这边尽快安排联调环境对接。"},
		},
	}

	// Bean captured both [我] and substantial remote speaker explanation on speakerphone.
	ext := SessionInput{
		SessionID: "bean-full-speakerphone",
		StartedAt: base,
		EndedAt:   base.Add(15 * time.Minute),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 20_000, Text: "请帮我介绍一下你们这边的核心交付时间表。"},
			{ID: 11, SpeakerLabel: "spk_1", StartMs: 25_000, EndMs: 50_000, Text: "第一阶段在周五完成认证模块重构和全量自动化回归测试。"},
			{ID: 12, SpeakerLabel: "spk_1", StartMs: 52_000, EndMs: 75_000, Text: "第二阶段下周二开放灰度环境给客户端团队验收性能基线和弱网重连逻辑。"},
			{ID: 13, SpeakerLabel: "spk_0", StartMs: 80_000, EndMs: 90_000, Text: "收到，那我这边尽快安排联调环境对接。"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if res.IsDuplicate {
		t.Fatalf("expected bean recording with uncovered remote speech NOT to fold when desktop right track failed, got %+v", res)
	}
	if res.UncoveredChars <= 50 {
		t.Fatalf("expected substantial uncovered remote speech, got UncoveredChars=%d", res.UncoveredChars)
	}
}

func TestAnalyzeDistinctMeetingsWithSimilarVocabularyDoNotFalselyFold(t *testing.T) {
	base := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-meeting-a",
		StartedAt: base,
		EndedAt:   base.Add(30 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 20_000, Text: "我们上午先把 Kubernetes 集群的监控告警和 PostgreSQL 主从切换测一遍。"},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 60_000, EndMs: 75_000, Text: "顺便检查一下 Redis 缓存击穿保护和网关限流阈值配置是否正确。"},
			{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 120_000, EndMs: 135_000, Text: "如果压测指标都达标，我们中午十二点前就把灰度发布单提掉。"},
		},
	}

	// Case 1: Different meeting starting 2 minutes later using similar tech buzzwords in different order/context.
	extSimilarTopic := SessionInput{
		SessionID: "bean-meeting-b",
		StartedAt: base.Add(2 * time.Minute),
		EndedAt:   base.Add(32 * time.Minute),
		Segments: []Segment{
			{ID: 20, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 25_000, Text: "刚才客户问起网关限流阈值在双十一大促期间能不能支持动态热更新。"},
			{ID: 21, SpeakerLabel: "spk_1", StartMs: 55_000, EndMs: 70_000, Text: "另外他们希望把 PostgreSQL 备份迁移到异地灾备机房并做演练。"},
			{ID: 22, SpeakerLabel: "spk_0", StartMs: 115_000, EndMs: 130_000, Text: "关于 Kubernetes 节点自动扩缩容策略，我们下周一再拉运维同学一起过方案。"},
		},
	}

	resSimilar := Analyze(extSimilarTopic, []SessionInput{dual}, DefaultOptions())
	if resSimilar.IsDuplicate {
		t.Fatalf("expected distinct meeting with shared domain vocabulary NOT to fold, got %+v", resSimilar)
	}

	// Case 2: Identical text repeated 10 minutes later (outside MaxClockOffset=5m).
	extLater := SessionInput{
		SessionID: "bean-10m-later",
		StartedAt: base.Add(10 * time.Minute),
		EndedAt:   base.Add(40 * time.Minute),
		Segments: []Segment{
			{ID: 30, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 20_000, Text: "我们上午先把 Kubernetes 集群的监控告警和 PostgreSQL 主从切换测一遍。"},
			{ID: 31, SpeakerLabel: "spk_1", StartMs: 60_000, EndMs: 75_000, Text: "顺便检查一下 Redis 缓存击穿保护和网关限流阈值配置是否正确。"},
			{ID: 32, SpeakerLabel: "spk_0", StartMs: 120_000, EndMs: 135_000, Text: "如果压测指标都达标，我们中午十二点前就把灰度发布单提掉。"},
		},
	}

	resLater := Analyze(extLater, []SessionInput{dual}, DefaultOptions())
	if resLater.IsDuplicate {
		t.Fatalf("expected recording 10m apart (> MaxClockOffset=5m) NOT to fold, got %+v", resLater)
	}
}

func TestAnalyzeSelfSpeakerMatchesIdentifiesSelfInExternalSession(t *testing.T) {
	base := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-vp",
		StartedAt: base,
		EndedAt:   base.Add(10 * time.Minute),
		Segments: []Segment{
			{ID: 11, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 14_000, Text: "大家好，我是负责后端架构的，先同步一下本周进度。"},
			{ID: 12, SpeakerLabel: "spk_0", Channel: "right", StartMs: 16_000, EndMs: 25_000, Text: "客户端这边已经完成了桌面托盘设置界面的全部联调。"},
			{ID: 13, SpeakerLabel: "[我]", Channel: "left", StartMs: 28_000, EndMs: 38_000, Text: "太好了，接下来我们可以直接接入服务端声纹自闭环能力。"},
		},
	}

	ext := SessionInput{
		SessionID: "bean-vp",
		StartedAt: base.Add(30 * time.Second),
		EndedAt:   base.Add(10*time.Minute + 30*time.Second),
		Segments: []Segment{
			{ID: 201, SpeakerLabel: "spk_2", StartMs: 5_000, EndMs: 14_000, Text: "大家好，我是负责后端架构的，先同步一下本周进度。"},
			{ID: 202, SpeakerLabel: "spk_0", StartMs: 16_000, EndMs: 25_000, Text: "客户端这边已经完成了桌面托盘设置界面的全部联调。"},
			{ID: 203, SpeakerLabel: "spk_2", StartMs: 28_000, EndMs: 38_000, Text: "太好了，接下来我们可以直接接入服务端声纹自闭环能力。"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if !res.IsDuplicate {
		t.Fatalf("expected duplicate, got %+v", res)
	}
	if len(res.SelfSpeakerMatches) != 1 {
		t.Fatalf("SelfSpeakerMatches = %+v, want exactly 1 self speaker (spk_2)", res.SelfSpeakerMatches)
	}
	sm := res.SelfSpeakerMatches[0]
	if sm.SpeakerLabel != "spk_2" || sm.MatchRatio < 0.95 || len(sm.AlignedSegments) != 2 {
		t.Fatalf("unexpected SelfSpeakerMatch: %+v", sm)
	}
	if sm.AlignedSegments[0].ExternalSegmentID != 201 || sm.AlignedSegments[0].DualSegmentID != 11 {
		t.Fatalf("unexpected first aligned pair: %+v", sm.AlignedSegments[0])
	}
	if sm.AlignedSegments[1].ExternalSegmentID != 203 || sm.AlignedSegments[1].DualSegmentID != 13 {
		t.Fatalf("unexpected second aligned pair: %+v", sm.AlignedSegments[1])
	}
}
