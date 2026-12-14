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

	extIsolated := SessionInput{
		SessionID: "bean-backchannel-isolated",
		StartedAt: base,
		EndedAt:   base.Add(20 * time.Second),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 6_000, Text: "嗯。"},
			{ID: 11, SpeakerLabel: "spk_0", StartMs: 8_000, EndMs: 9_500, Text: "好的！"},
			{ID: 12, SpeakerLabel: "spk_0", StartMs: 12_000, EndMs: 13_000, Text: "行"},
		},
	}

	res := Analyze(extIsolated, []SessionInput{dual}, DefaultOptions())
	if res.IsDuplicate {
		t.Fatalf("expected isolated backchannel-only recording NOT to fold, got %+v", res)
	}
	if res.TotalEffectiveChars != 0 {
		t.Fatalf("TotalEffectiveChars = %d, want 0 (isolated <=2 rune fillers skipped)", res.TotalEffectiveChars)
	}

	extClose := SessionInput{
		SessionID: "bean-backchannel-close",
		StartedAt: base,
		EndedAt:   base.Add(20 * time.Second),
		Segments: []Segment{
			{ID: 20, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 6_000, Text: "嗯。"},
			{ID: 21, SpeakerLabel: "spk_0", StartMs: 7_000, EndMs: 8_500, Text: "好的！"},
			{ID: 22, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 11_000, Text: "行"},
		},
	}
	resClose := Analyze(extClose, []SessionInput{dual}, DefaultOptions())
	if resClose.IsDuplicate {
		t.Fatalf("expected short close backchannel-only recording NOT to fold, got %+v", resClose)
	}
}

func TestAnalyzeDesktopRightTrackMutedFailurePreservesBeanRecording(t *testing.T) {
	base := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-muted-right",
		StartedAt: base,
		EndedAt:   base.Add(15 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 20_000, Text: "请帮我介绍一下你们这边的核心交付时间表。"},
			{ID: 2, SpeakerLabel: "[我]", Channel: "left", StartMs: 80_000, EndMs: 90_000, Text: "收到，那我这边尽快安排联调环境对接。"},
		},
	}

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

func TestAnalyzeUnrelatedEnglishDoesNotFoldAndDuplicateEnglishFolds(t *testing.T) {
	base := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-en",
		StartedAt: base,
		EndedAt:   base.Add(15 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 18_000, Text: "We need to deploy the Kubernetes cluster and configure PostgreSQL streaming replication before Friday."},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 20_000, EndMs: 35_000, Text: "Sure, I will benchmark the Terraform modules and verify all Prometheus alerting rules in staging."},
			{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 38_000, EndMs: 52_000, Text: "Let us also rotate the TLS certificates and archive the migration logs after the rollout finishes."},
		},
	}

	unrelatedExt := SessionInput{
		SessionID: "bean-en-unrelated",
		StartedAt: base,
		EndedAt:   base.Add(15 * time.Minute),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 18_000, Text: "The weather forecast for this weekend looks sunny so we should hike along the coastal trail early."},
			{ID: 11, SpeakerLabel: "spk_1", StartMs: 20_000, EndMs: 35_000, Text: "Afterwards we can pick up fresh basil and tomatoes at the farmers market to make homemade pasta."},
			{ID: 12, SpeakerLabel: "spk_0", StartMs: 38_000, EndMs: 52_000, Text: "Remember to bring extra water bottles and a lightweight jacket because the breeze gets chilly later."},
		},
	}

	resUnrelated := Analyze(unrelatedExt, []SessionInput{dual}, DefaultOptions())
	if resUnrelated.IsDuplicate || resUnrelated.CoveredChars != 0 {
		t.Fatalf("unrelated English prose must not fold or match chars, got %+v", resUnrelated)
	}

	dupExt := SessionInput{
		SessionID: "bean-en-dup",
		StartedAt: base.Add(2 * time.Minute),
		EndedAt:   base.Add(17 * time.Minute),
		Segments: []Segment{
			{ID: 20, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 18_000, Text: "We need to deploy the kubernets cluster and configure PostgreSQL streaming replication before Friday."},
			{ID: 21, SpeakerLabel: "spk_1", StartMs: 20_000, EndMs: 35_000, Text: "Sure I will benchmark the Terraform modules and verify all Prometheus alerting rules in staging."},
			{ID: 22, SpeakerLabel: "spk_0", StartMs: 38_000, EndMs: 52_000, Text: "Let us also rotate the TLS certificates and archive the migration logs after the rollout finishes."},
		},
	}

	resDup := Analyze(dupExt, []SessionInput{dual}, DefaultOptions())
	if !resDup.IsDuplicate || resDup.PrimaryDualSessionID != "dual-en" {
		t.Fatalf("duplicate English meeting should fold, got %+v", resDup)
	}
}

func TestAnalyzeMergedMeetingAndAfterchatSingleSegmentNotFolded(t *testing.T) {
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	meetingPart := "今天上午的季度架构评审我们主要确认了数据库读写分离方案、全文检索分片阈值、监控告警延迟指标以及灰度发布回滚预案，所有研发同学都明确了各自交付节点。"
	afterchatPart := "对了刚才散会走出会议室顺便跟你单独说一声，下个月大客户现场交付的差旅预算和硬件采购清单明天中午前一定要重新核对完再发给财务审批。"

	dual := SessionInput{
		SessionID: "dual-merged",
		StartedAt: base,
		EndedAt:   base.Add(5 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 35_000, Text: meetingPart},
		},
	}

	ext := SessionInput{
		SessionID: "bean-merged-single-seg",
		StartedAt: base,
		EndedAt:   base.Add(5 * time.Minute),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 60_000, Text: meetingPart + afterchatPart},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if res.IsDuplicate {
		t.Fatalf("merged meeting+afterchat segment must not fold, got %+v", res)
	}
	if res.MaxContiguousUncoveredChars <= 50 {
		t.Fatalf("MaxContiguousUncoveredChars = %d, want > 50", res.MaxContiguousUncoveredChars)
	}
}

func TestAnalyzeOutsideDualWindowAfterchatProtectedEvenWhenShort(t *testing.T) {
	base := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-ended",
		StartedAt: base,
		EndedAt:   base.Add(3 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 40_000, Text: "我们今天逐项核对数据库索引优化、异步任务重试租约机制以及向量缓存内存占用基线。"},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 50_000, EndMs: 90_000, Text: "目前全量索引峰值内存稳定在三十八兆左右，单次检索平均耗时控制在十二毫秒以内。"},
			{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 100_000, EndMs: 150_000, Text: "那本次线上技术评审就先到这里，大家按计划推进联调并在周五前完成最终验收。"},
		},
	}

	ext := SessionInput{
		SessionID: "bean-short-outside-tail",
		StartedAt: base,
		EndedAt:   base.Add(4 * time.Minute),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 40_000, Text: "我们今天逐项核对数据库索引优化、异步任务重试租约机制以及向量缓存内存占用基线。"},
			{ID: 11, SpeakerLabel: "spk_1", StartMs: 50_000, EndMs: 90_000, Text: "目前全量索引峰值内存稳定在三十八兆左右，单次检索平均耗时控制在十二毫秒以内。"},
			{ID: 12, SpeakerLabel: "spk_0", StartMs: 100_000, EndMs: 150_000, Text: "那本次线上技术评审就先到这里，大家按计划推进联调并在周五前完成最终验收。"},
			{ID: 13, SpeakerLabel: "spk_2", StartMs: 205_000, EndMs: 220_000, Text: "散会后顺便说一下明天上午十点客户来访记得准备合同。"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if res.IsDuplicate {
		t.Fatalf("short post-meeting speech strictly outside dual span must prevent folding, got %+v", res)
	}
	if res.OutsideDualUncoveredChars < 15 || res.OutsideDualUncoveredSegments != 1 {
		t.Fatalf("expected OutsideDualUncoveredChars>=15 and segments=1, got %+v", res)
	}
}

func TestAnalyzeSingleUseNoEvidenceReuseAndContradictoryMultiDualOffsets(t *testing.T) {
	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	dualSingle := SessionInput{
		SessionID: "dual-one-phrase",
		StartedAt: base,
		EndedAt:   base.Add(5 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 15_000, Text: "我们今天确认一下发布窗口和回滚演练的责任人安排。"},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 20_000, EndMs: 21_000, Text: "没问题"},
		},
	}

	extRepeated := SessionInput{
		SessionID: "bean-seven-phrases",
		StartedAt: base,
		EndedAt:   base.Add(5 * time.Minute),
		Segments: []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 15_000, Text: "我们今天确认一下发布窗口和回滚演练的责任人安排。"},
			{ID: 11, SpeakerLabel: "spk_1", StartMs: 16_000, EndMs: 17_000, Text: "没问题"},
			{ID: 12, SpeakerLabel: "spk_1", StartMs: 18_000, EndMs: 19_000, Text: "没问题"},
			{ID: 13, SpeakerLabel: "spk_1", StartMs: 20_000, EndMs: 21_000, Text: "没问题"},
			{ID: 14, SpeakerLabel: "spk_1", StartMs: 22_000, EndMs: 23_000, Text: "没问题"},
			{ID: 15, SpeakerLabel: "spk_1", StartMs: 24_000, EndMs: 25_000, Text: "没问题"},
			{ID: 16, SpeakerLabel: "spk_1", StartMs: 26_000, EndMs: 27_000, Text: "没问题"},
			{ID: 17, SpeakerLabel: "spk_1", StartMs: 28_000, EndMs: 29_000, Text: "没问题"},
		},
	}

	resReuse := Analyze(extRepeated, []SessionInput{dualSingle}, DefaultOptions())
	if resReuse.UncoveredChars < 18 {
		t.Fatalf("one dual phrase must cover at most one external utterance, got UncoveredChars=%d (%+v)", resReuse.UncoveredChars, resReuse)
	}
	if resReuse.IsDuplicate {
		t.Fatalf("seven uncovered-by-single-use utterances should drop coverage below 0.75, got %+v", resReuse)
	}

	dualA := SessionInput{
		SessionID: "dual-a",
		StartedAt: base,
		EndedAt:   base.Add(1 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 25_000, Text: "第一段关于移动端离线缓存同步与弱网重试策略的技术说明。"},
		},
	}
	dualB := SessionInput{
		SessionID: "dual-b",
		StartedAt: base.Add(2 * time.Minute),
		EndedAt:   base.Add(3 * time.Minute),
		Segments: []Segment{
			{ID: 2, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 25_000, Text: "第二段关于服务端分布式锁和冷热数据归档清理周期的评审意见。"},
		},
	}
	extSwapped := SessionInput{
		SessionID: "bean-swapped",
		StartedAt: base,
		EndedAt:   base.Add(3 * time.Minute),
		Segments: []Segment{
			{ID: 20, SpeakerLabel: "spk_0", StartMs: 10_000, EndMs: 25_000, Text: "第二段关于服务端分布式锁和冷热数据归档清理周期的评审意见。"},
			{ID: 21, SpeakerLabel: "spk_0", StartMs: 130_000, EndMs: 145_000, Text: "第一段关于移动端离线缓存同步与弱网重试策略的技术说明。"},
		},
	}

	resContra := Analyze(extSwapped, []SessionInput{dualA, dualB}, DefaultOptions())
	if resContra.IsDuplicate {
		t.Fatalf("contradictory multi-dual offsets (+120s vs -120s) must not combine to fold, got %+v", resContra)
	}
	if len(resContra.DualMatches) != 1 {
		t.Fatalf("expected compatible cluster size 1, got %d (%+v)", len(resContra.DualMatches), resContra.DualMatches)
	}
}

func TestAnalyzeRightTrackReadbackNotAttributedToSelfSpeaker(t *testing.T) {
	base := time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)

	dual := SessionInput{
		SessionID: "dual-readback",
		StartedAt: base,
		EndedAt:   base.Add(10 * time.Minute),
		Segments: []Segment{
			{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 18_000, Text: "我们下周三下午两点准时发布核心版本并通知全部客户。"},
			{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 20_000, EndMs: 28_000, Text: "我们下周三下午两点准时发布核心版本并通知全部客户。"},
			{ID: 3, SpeakerLabel: "spk_0", Channel: "right", StartMs: 32_000, EndMs: 42_000, Text: "测试团队明天上午会提交最终压测报告和回滚演练清单。"},
			{ID: 4, SpeakerLabel: "[我]", Channel: "left", StartMs: 46_000, EndMs: 56_000, Text: "收到，我把生产环境变更工单和值班排期表提前准备好。"},
		},
	}

	ext := SessionInput{
		SessionID: "bean-readback",
		StartedAt: base,
		EndedAt:   base.Add(10 * time.Minute),
		Segments: []Segment{
			{ID: 101, SpeakerLabel: "spk_remote", StartMs: 20_000, EndMs: 28_000, Text: "我们下周三下午两点准时发布核心版本并通知全部客户。"},
			{ID: 102, SpeakerLabel: "spk_remote", StartMs: 32_000, EndMs: 42_000, Text: "测试团队明天上午会提交最终压测报告和回滚演练清单。"},
			{ID: 103, SpeakerLabel: "spk_me", StartMs: 46_000, EndMs: 56_000, Text: "收到，我把生产环境变更工单和值班排期表提前准备好。"},
		},
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if !res.IsDuplicate {
		t.Fatalf("expected duplicate, got %+v", res)
	}
	if len(res.SelfSpeakerMatches) != 1 || res.SelfSpeakerMatches[0].SpeakerLabel != "spk_me" {
		t.Fatalf("SelfSpeakerMatches must attribute only spk_me and exclude remote readback spk_remote, got %+v", res.SelfSpeakerMatches)
	}
}

func TestAnalyzeLongMeetingScatteredASRTyposFolds(t *testing.T) {
	base := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)

	const numTurns = 160
	dualSegs := make([]Segment, 0, numTurns)
	extSegs := make([]Segment, 0, numTurns)

	topics := []string{
		"存储引擎索引压缩比与写放大控制指标",
		"网关限流熔断阈值与弱网重连退避策略",
		"客户端音频采集缓冲区与断电切片落盘",
		"离线录音豆游标推进与哈希幂等校验",
		"混合检索内存峰值与余弦打分精度基线",
		"桌面托盘状态同步与黑名单进程热更新",
		"云端转写热词透传与稀疏词级错字校对",
		"会话摘要结构化输出与待审草稿审批流",
	}
	prefixes := []string{"我们复盘", "接下来看", "继续核对", "同步一下", "重点确认"}
	digits := []string{"零", "一", "二", "三", "四", "五", "六", "七", "八", "九"}
	numCN := func(n int) string {
		return digits[n/100] + digits[(n/10)%10] + digits[n%10]
	}

	for i := range numTurns {
		startMs := int64(i * 15_000)
		endMs := startMs + 12_000
		turnText := prefixes[i%len(prefixes)] + "第" + numCN(i+1) + "项" + topics[i%len(topics)] + "并记录阶段验收结论"
		dualSegs = append(dualSegs, Segment{
			ID: int64(i + 1), SpeakerLabel: "[我]", Channel: "left",
			StartMs: startMs, EndMs: endMs, Text: turnText,
		})
		extText := turnText
		if i%10 == 4 {
			extText = prefixes[i%len(prefixes)] + "第" + numCN(i+1) + "项" + topics[i%len(topics)] + "乱码识别失败十个字词"
		}
		extSegs = append(extSegs, Segment{
			ID: int64(1000 + i), SpeakerLabel: "spk_0",
			StartMs: startMs, EndMs: endMs, Text: extText,
		})
	}

	dual := SessionInput{
		SessionID: "dual-long-45m",
		StartedAt: base,
		EndedAt:   base.Add(45 * time.Minute),
		Segments:  dualSegs,
	}
	ext := SessionInput{
		SessionID: "bean-long-45m",
		StartedAt: base.Add(20 * time.Second),
		EndedAt:   base.Add(45*time.Minute + 20*time.Second),
		Segments:  extSegs,
	}

	res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
	if !res.IsDuplicate {
		t.Fatalf("expected 45-min meeting with scattered short ASR dropouts to fold, got %+v", res)
	}
	if res.UncoveredChars <= 80 {
		t.Fatalf("expected total scattered uncovered > 80 to exercise long-meeting budget, got %d", res.UncoveredChars)
	}
	if res.MaxContiguousUncoveredChars > 50 {
		t.Fatalf("MaxContiguousUncoveredChars = %d, want <= 50", res.MaxContiguousUncoveredChars)
	}
}

func TestAnalyzeBoundary300sSkewRepeated41LinesTwoCharSplitsAndMissingTimestamps(t *testing.T) {
	base := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)

	t.Run("boundary_plus_minus_300s", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-300s",
			StartedAt: base,
			EndedAt:   base.Add(10 * time.Minute),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 18_000, Text: "边界时钟偏移测试确保刚好五分钟偏差的录音豆仍能稳定对齐。"},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 22_000, EndMs: 36_000, Text: "同时超过十分钟的独立会议必须继续被安全排除避免误折叠。"},
			},
		}
		for _, skew := range []time.Duration{299 * time.Second, 300 * time.Second, -299 * time.Second, -300 * time.Second} {
			ext := SessionInput{
				SessionID: "bean-300s",
				StartedAt: base.Add(skew),
				EndedAt:   base.Add(10*time.Minute + skew),
				Segments: []Segment{
					{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 18_000, Text: "边界时钟偏移测试确保刚好五分钟偏差的录音豆仍能稳定对齐。"},
					{ID: 11, SpeakerLabel: "spk_1", StartMs: 22_000, EndMs: 36_000, Text: "同时超过十分钟的独立会议必须继续被安全排除避免误折叠。"},
				},
			}
			res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
			if !res.IsDuplicate {
				t.Fatalf("skew=%v expected IsDuplicate=true, got %+v", skew, res)
			}
		}
	})

	t.Run("repeated_41_lines", func(t *testing.T) {
		dualSegs := make([]Segment, 0, 41)
		extSegs := make([]Segment, 0, 41)
		for i := range 41 {
			s := int64(i * 6_000)
			e := s + 4_000
			dualSegs = append(dualSegs, Segment{
				ID: int64(i + 1), SpeakerLabel: "[我]", Channel: "left",
				StartMs: s, EndMs: e, Text: "继续同步当前版本构建结果",
			})
			extSegs = append(extSegs, Segment{
				ID: int64(100 + i), SpeakerLabel: "spk_0",
				StartMs: s, EndMs: e, Text: "继续同步当前版本构建结果",
			})
		}
		res := Analyze(
			SessionInput{SessionID: "bean-41", StartedAt: base.Add(30 * time.Second), EndedAt: base.Add(5*time.Minute + 30*time.Second), Segments: extSegs},
			[]SessionInput{{SessionID: "dual-41", StartedAt: base, EndedAt: base.Add(5 * time.Minute), Segments: dualSegs}},
			DefaultOptions(),
		)
		if !res.IsDuplicate || res.CoverageRatio < 0.99 {
			t.Fatalf("41 repeated phrases should still fold with high coverage, got %+v", res)
		}
	})

	t.Run("dual_2_char_split_segments", func(t *testing.T) {
		chunks := []string{"我们", "今天", "确认", "一下", "数据", "库索", "引和", "语音", "去重", "方案", "落地", "细节"}
		dualSegs := make([]Segment, 0, len(chunks))
		for i, c := range chunks {
			dualSegs = append(dualSegs, Segment{
				ID: int64(i + 1), SpeakerLabel: "[我]", Channel: "left",
				StartMs: int64(i * 1000), EndMs: int64(i*1000 + 800), Text: c,
			})
		}
		ext := SessionInput{
			SessionID: "bean-joined",
			StartedAt: base.Add(10 * time.Second),
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{ID: 50, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 12_000, Text: "我们今天确认一下数据库索引和语音去重方案落地细节。"},
			},
		}
		res := Analyze(ext, []SessionInput{{SessionID: "dual-2char", StartedAt: base, EndedAt: base.Add(2 * time.Minute), Segments: dualSegs}}, DefaultOptions())
		if !res.IsDuplicate || res.CoverageRatio < 0.99 {
			t.Fatalf("2-char split dual segments should merge within 1.5s gap and fold, got %+v", res)
		}
	})

	t.Run("missing_segment_timestamps_guard", func(t *testing.T) {
		segs := make([]Segment, 0, 200)
		for i := range 200 {
			segs = append(segs, Segment{
				ID: int64(i + 1), SpeakerLabel: "spk_0",
				StartMs: 0, EndMs: 0, Text: "这是一段缺失时间戳的转录片段用于验证性能保护机制",
			})
		}
		start := time.Now()
		res := Analyze(
			SessionInput{SessionID: "bean-nots", StartedAt: base, EndedAt: base.Add(10 * time.Minute), Segments: segs},
			[]SessionInput{{SessionID: "dual-nots", StartedAt: base, EndedAt: base.Add(10 * time.Minute), Segments: segs}},
			DefaultOptions(),
		)
		elapsed := time.Since(start)
		if res.IsDuplicate {
			t.Fatalf("missing-timestamp session should conservatively skip folding, got %+v", res)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("missing-timestamp guard took too long: %v", elapsed)
		}
	})
}

func TestAnalyzeRound2Regressions(t *testing.T) {
	base := time.Date(2026, 12, 14, 16, 0, 0, 0, time.UTC)

	t.Run("probe1_overlapping_same_track_diarized_segments", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-overlap",
			StartedAt: base,
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{
					ID: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 10_000, EndMs: 55_000,
					Text: "今天我们详细梳理一下数据库索引压缩策略、查询延迟监控指标以及跨机房容灾演练的全链路自动化验收方案。",
				},
				{
					ID: 2, SpeakerLabel: "spk_1", Channel: "right", StartMs: 15_000, EndMs: 21_000,
					Text: "插一句客户端重连超时阈值也要同步调整到十秒以内。",
				},
				{
					ID: 3, SpeakerLabel: "spk_0", Channel: "right", StartMs: 56_000, EndMs: 70_000,
					Text: "收到，我会把重连超时阈值和压测基线一起补充到上线检查清单里。",
				},
			},
		}
		ext := SessionInput{
			SessionID: "bean-overlap",
			StartedAt: base,
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{
					ID: 10, SpeakerLabel: "spk_a", StartMs: 10_000, EndMs: 55_000,
					Text: "今天我们详细梳理一下数据库索引压缩策略、查询延迟监控指标以及跨机房容灾演练的全链路自动化验收方案。",
				},
				{
					ID: 11, SpeakerLabel: "spk_b", StartMs: 15_000, EndMs: 21_000,
					Text: "插一句客户端重连超时阈值也要同步调整到十秒以内。",
				},
				{
					ID: 12, SpeakerLabel: "spk_a", StartMs: 56_000, EndMs: 70_000,
					Text: "收到，我会把重连超时阈值和压测基线一起补充到上线检查清单里。",
				},
			},
		}
		res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
		if !res.IsDuplicate || res.CoverageRatio < 0.99 || res.UncoveredChars != 0 {
			t.Fatalf("overlapping same-track verbatim audio must fully cover and fold, got %+v", res)
		}
	})

	t.Run("probe2_greedy_tail_phrase_does_not_lockout_next_segment", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-tail",
			StartedAt: base,
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{
					ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 8_000,
					Text: "我们先核对今天发布窗口里数据库迁移脚本和回滚演练步骤。",
				},
				{
					ID: 2, SpeakerLabel: "[我]", Channel: "left", StartMs: 11_000, EndMs: 24_000,
					Text: "然后把全量单元测试、并发竞态检查、离线音频归档清理以及灰度监控面板全部验证完，和这个方案。",
				},
			},
		}
		ext := SessionInput{
			SessionID: "bean-tail",
			StartedAt: base,
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{
					ID: 10, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 10_000,
					Text: "我们先核对今天发布窗口里数据库迁移脚本和回滚演练步骤，和这个方案。",
				},
				{
					ID: 11, SpeakerLabel: "spk_0", StartMs: 11_000, EndMs: 24_000,
					Text: "然后把全量单元测试、并发竞态检查、离线音频归档清理以及灰度监控面板全部验证完，和这个方案。",
				},
			},
		}
		res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
		if !res.IsDuplicate || res.CoverageRatio < 0.92 {
			t.Fatalf("common trailing phrase must not lock out next verbatim segment, got %+v", res)
		}
	})

	t.Run("muted_remote_echo_plus_35_char_new_turn_not_folded", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-muted-echo",
			StartedAt: base,
			EndedAt:   base.Add(5 * time.Minute),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 20_000, Text: "请同步一下核心搜索接口的内存占用、缓存命中率以及弱网重试超时参数的最终压测数据。"},
				{ID: 2, SpeakerLabel: "[我]", Channel: "left", StartMs: 22_000, EndMs: 36_000, Text: "另外关于下周客户演示环境的域名证书轮换和日志脱敏开关，我们今天也一并确认掉。"},
				{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 60_000, EndMs: 75_000, Text: "好的没问题，那我下午就把发布单提上去并安排值班同学跟踪告警指标变化情况。"},
			},
		}
		ext := SessionInput{
			SessionID: "bean-muted-echo",
			StartedAt: base,
			EndedAt:   base.Add(5 * time.Minute),
			Segments: []Segment{
				{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 20_000, Text: "请同步一下核心搜索接口的内存占用、缓存命中率以及弱网重试超时参数的最终压测数据。"},
				{ID: 11, SpeakerLabel: "spk_0", StartMs: 22_000, EndMs: 36_000, Text: "另外关于下周客户演示环境的域名证书轮换和日志脱敏开关，我们今天也一并确认掉。"},
				{ID: 12, SpeakerLabel: "spk_1", StartMs: 38_000, EndMs: 55_000, Text: "我们今天也一并确认掉，但是法务刚才紧急叫停了海外节点签约，必须先补签数据跨境合规补充协议。"},
				{ID: 13, SpeakerLabel: "spk_0", StartMs: 60_000, EndMs: 75_000, Text: "好的没问题，那我下午就把发布单提上去并安排值班同学跟踪告警指标变化情况。"},
			},
		}
		res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
		if res.IsDuplicate {
			t.Fatalf("muted remote new turn (>25 contiguous uncovered chars after short echo) must not fold, got %+v", res)
		}
		if res.MaxContiguousUncoveredChars <= 25 {
			t.Fatalf("MaxContiguousUncoveredChars = %d, want > 25", res.MaxContiguousUncoveredChars)
		}
	})

	t.Run("external_15x2char_split_post_meeting_protected", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-end-75s",
			StartedAt: base,
			EndedAt:   base.Add(75 * time.Second),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 30_000, Text: "今天季度技术评审我们确认了数据库索引优化、检索事务快照和离线录音豆同步幂等校验。"},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 35_000, EndMs: 70_000, Text: "明白，我会在发布前把压测基线、回归用例和灰度回滚步骤全部整理好发给大家复核。"},
			},
		}
		afterChunks := []string{"散会", "以后", "单独", "跟你", "确认", "一下", "明天", "上午", "客户", "现场", "交付", "合同", "报价", "必须", "重算"}
		extSegs := []Segment{
			{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 30_000, Text: "今天季度技术评审我们确认了数据库索引优化、检索事务快照和离线录音豆同步幂等校验。"},
			{ID: 11, SpeakerLabel: "spk_1", StartMs: 35_000, EndMs: 70_000, Text: "明白，我会在发布前把压测基线、回归用例和灰度回滚步骤全部整理好发给大家复核。"},
		}
		for i, c := range afterChunks {
			s := int64(80_000 + i*1000)
			extSegs = append(extSegs, Segment{
				ID: int64(100 + i), SpeakerLabel: "spk_2", StartMs: s, EndMs: s + 800, Text: c,
			})
		}
		ext := SessionInput{
			SessionID: "bean-15x2char-after",
			StartedAt: base,
			EndedAt:   base.Add(100 * time.Second),
			Segments:  extSegs,
		}
		res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
		if res.IsDuplicate {
			t.Fatalf("15x2-char split post-meeting conversation must not disappear or fold, got %+v", res)
		}
		if res.OutsideDualUncoveredChars < 30 {
			t.Fatalf("OutsideDualUncoveredChars = %d, want >= 30", res.OutsideDualUncoveredChars)
		}

		inWinChunks := []string{"今天", "季度", "技术", "评审", "我们", "确认", "了数", "据库", "索引", "优化", "检索", "事务", "快照", "和离", "线录"}
		inWinSegs := make([]Segment, 0, len(inWinChunks))
		for i, c := range inWinChunks {
			s := int64(5_000 + i*1000)
			inWinSegs = append(inWinSegs, Segment{
				ID: int64(200 + i), SpeakerLabel: "spk_0", StartMs: s, EndMs: s + 800, Text: c,
			})
		}
		resInWin := Analyze(
			SessionInput{SessionID: "bean-15x2char-inwin", StartedAt: base, EndedAt: base.Add(75 * time.Second), Segments: inWinSegs},
			[]SessionInput{dual},
			DefaultOptions(),
		)
		if !resInWin.IsDuplicate || resInWin.CoverageRatio < 0.99 {
			t.Fatalf("15x2-char split verbatim external segments inside dual window should merge and fold, got %+v", resInWin)
		}
	})

	t.Run("post_meeting_500ms_after_dual_end_chinese_and_english", func(t *testing.T) {
		dualCN := SessionInput{
			SessionID: "dual-cn-60s",
			StartedAt: base,
			EndedAt:   base.Add(60 * time.Second),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 28_000, Text: "我们今天复盘了核心网关限流策略、日志归档周期和监控告警延迟基线指标。"},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 32_000, EndMs: 58_000, Text: "好的，线上会议到这里结束，大家按排期推进联调并在周五前提交最终验收报告。"},
			},
		}
		extCN := SessionInput{
			SessionID: "bean-cn-60500ms",
			StartedAt: base,
			EndedAt:   base.Add(72 * time.Second),
			Segments: []Segment{
				{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 28_000, Text: "我们今天复盘了核心网关限流策略、日志归档周期和监控告警延迟基线指标。"},
				{ID: 11, SpeakerLabel: "spk_1", StartMs: 32_000, EndMs: 58_000, Text: "好的，线上会议到这里结束，大家按排期推进联调并在周五前提交最终验收报告。"},
				{ID: 12, SpeakerLabel: "spk_2", StartMs: 60_500, EndMs: 70_000, Text: "对了走出会议室提醒你一句明天上午十点记得带客户保密协议和公章。"},
			},
		}
		resCN := Analyze(extCN, []SessionInput{dualCN}, DefaultOptions())
		if resCN.IsDuplicate {
			t.Fatalf("29-char Chinese turn 0.5s after dual end must not fold, got %+v", resCN)
		}
		if resCN.OutsideDualUncoveredChars < 15 {
			t.Fatalf("Chinese OutsideDualUncoveredChars = %d, want >= 15", resCN.OutsideDualUncoveredChars)
		}

		dualEN := SessionInput{
			SessionID: "dual-en-60s",
			StartedAt: base,
			EndedAt:   base.Add(60 * time.Second),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 28_000, Text: "We finalized the Kubernetes cluster upgrade schedule and PostgreSQL failover runbook for Friday morning."},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 32_000, EndMs: 58_000, Text: "Sounds good, I will publish the Terraform diff and verify Prometheus alerts before wrapping up today."},
			},
		}
		extEN := SessionInput{
			SessionID: "bean-en-60500ms",
			StartedAt: base,
			EndedAt:   base.Add(72 * time.Second),
			Segments: []Segment{
				{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 28_000, Text: "We finalized the Kubernetes cluster upgrade schedule and PostgreSQL failover runbook for Friday morning."},
				{ID: 11, SpeakerLabel: "spk_1", StartMs: 32_000, EndMs: 58_000, Text: "Sounds good, I will publish the Terraform diff and verify Prometheus alerts before wrapping up today."},
				{ID: 12, SpeakerLabel: "spk_2", StartMs: 60_500, EndMs: 70_000, Text: "Cancel tomorrow's interview and send Sarah the revised employment contract immediately."},
			},
		}
		resEN := Analyze(extEN, []SessionInput{dualEN}, DefaultOptions())
		if resEN.IsDuplicate {
			t.Fatalf("12-word English turn 0.5s after dual end must not fold, got %+v", resEN)
		}
		if resEN.OutsideDualUncoveredChars < 15 {
			t.Fatalf("English OutsideDualUncoveredChars = %d, want >= 15", resEN.OutsideDualUncoveredChars)
		}
	})

	t.Run("weak_3char_dual_cannot_expand_protection_window", func(t *testing.T) {
		dualMain := SessionInput{
			SessionID: "dual-main",
			StartedAt: base,
			EndedAt:   base.Add(60 * time.Second),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 28_000, Text: "我们先过一遍服务端数据库去重收敛逻辑和检索索引并发一致性方案。"},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 32_000, EndMs: 55_000, Text: "确认无误，那线上评审部分先到这里，大家按节点推进研发与验收。"},
			},
		}
		dualWeak := SessionInput{
			SessionID: "dual-weak-3char",
			StartedAt: base.Add(62 * time.Second),
			EndedAt:   base.Add(180 * time.Second),
			Segments: []Segment{
				{ID: 10, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 8_000, Text: "没问题"},
				{ID: 11, SpeakerLabel: "spk_0", Channel: "right", StartMs: 20_000, EndMs: 40_000, Text: "这是另一场完全不相关的设计评审会议讨论图标配色与排版规范。"},
			},
		}
		ext := SessionInput{
			SessionID: "bean-weak-window",
			StartedAt: base,
			EndedAt:   base.Add(120 * time.Second),
			Segments: []Segment{
				{ID: 20, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 28_000, Text: "我们先过一遍服务端数据库去重收敛逻辑和检索索引并发一致性方案。"},
				{ID: 21, SpeakerLabel: "spk_1", StartMs: 32_000, EndMs: 55_000, Text: "确认无误，那线上评审部分先到这里，大家按节点推进研发与验收。"},
				{ID: 22, SpeakerLabel: "spk_2", StartMs: 67_000, EndMs: 70_000, Text: "没问题"},
				{ID: 23, SpeakerLabel: "spk_2", StartMs: 75_000, EndMs: 90_000, Text: "散会后顺便提醒你明天客户现场签约需要提前核对付款条款。"},
			},
		}
		res := Analyze(ext, []SessionInput{dualMain, dualWeak}, DefaultOptions())
		if res.IsDuplicate {
			t.Fatalf("weak 3-char dual must not expand dual window to swallow post-meeting speech, got %+v", res)
		}
		if len(res.DualMatches) != 1 || res.DualMatches[0].DualSessionID != "dual-main" {
			t.Fatalf("DualMatches = %+v, want only dual-main", res.DualMatches)
		}
	})

	t.Run("english_same_syntax_different_topic_no_cross_word_bridge", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-baking",
			StartedAt: base,
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 20_000, Text: "Please check the oven temperature before baking the bread in the kitchen."},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 25_000, EndMs: 40_000, Text: "We should measure the flour weight before mixing the dough on the counter."},
			},
		}
		ext := SessionInput{
			SessionID: "bean-driving",
			StartedAt: base,
			EndedAt:   base.Add(2 * time.Minute),
			Segments: []Segment{
				{ID: 10, SpeakerLabel: "spk_0", StartMs: 5_000, EndMs: 20_000, Text: "Please check the engine fuel before driving the truck in the garage."},
				{ID: 11, SpeakerLabel: "spk_1", StartMs: 25_000, EndMs: 40_000, Text: "We should measure the tire pressure before loading the cargo on the trailer."},
			},
		}
		res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
		if res.IsDuplicate {
			t.Fatalf("same-syntax different-topic English must not fold via word bridging, got %+v", res)
		}
	})

	t.Run("single_segment_0_0_missing_timestamps_fast_skip", func(t *testing.T) {
		var huge string
		chunk := "这是一段缺失时间戳的超长单片段文本用于验证零零时间戳保护在分词前立即跳过避免耗时与内存暴涨"
		for range 400 {
			huge += chunk
		}
		start := time.Now()
		res := Analyze(
			SessionInput{
				SessionID: "bean-single-0-0",
				StartedAt: base,
				EndedAt:   base.Add(10 * time.Minute),
				Segments:  []Segment{{ID: 1, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 0, Text: huge}},
			},
			[]SessionInput{{
				SessionID: "dual-single-0-0",
				StartedAt: base,
				EndedAt:   base.Add(10 * time.Minute),
				Segments:  []Segment{{ID: 2, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 0, Text: huge}},
			}},
			DefaultOptions(),
		)
		elapsed := time.Since(start)
		if res.IsDuplicate {
			t.Fatalf("1-segment 0/0 recording must skip folding, got %+v", res)
		}
		if elapsed > 100*time.Millisecond {
			t.Fatalf("1-segment 0/0 guard took too long: %v", elapsed)
		}
	})

	t.Run("boundary_300s_skew_under_asymmetric_splitting", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-asym-300s",
			StartedAt: base,
			EndedAt:   base.Add(10 * time.Minute),
			Segments: []Segment{
				{
					ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 30_000,
					Text: "今天我们在边界时钟偏移三百秒的场景下验证非对称分段导致线性插值产生数秒偏差时仍然可以稳定收敛对齐。",
				},
			},
		}
		for _, skew := range []time.Duration{299 * time.Second, 300 * time.Second, -299 * time.Second, -300 * time.Second} {
			ext := SessionInput{
				SessionID: "bean-asym-300s",
				StartedAt: base.Add(skew),
				EndedAt:   base.Add(10*time.Minute + skew),
				Segments: []Segment{
					{ID: 10, SpeakerLabel: "spk_0", StartMs: 0, EndMs: 24_000, Text: "今天我们在边界时钟偏移三百秒的场景下验证非对称分段"},
					{ID: 11, SpeakerLabel: "spk_0", StartMs: 24_200, EndMs: 30_000, Text: "导致线性插值产生数秒偏差时仍然可以稳定收敛对齐。"},
				},
			}
			res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
			if !res.IsDuplicate {
				t.Fatalf("asymmetric split at skew=%v expected IsDuplicate=true, got %+v", skew, res)
			}
		}
	})

	t.Run("right_track_readback_with_4char_asr_drop_not_attributed_to_self", func(t *testing.T) {
		dual := SessionInput{
			SessionID: "dual-readback-drop",
			StartedAt: base,
			EndedAt:   base.Add(5 * time.Minute),
			Segments: []Segment{
				{ID: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 18_000, Text: "我们下周三下午两点准时发布核心版本并通知客户"},
				{ID: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 20_000, EndMs: 28_000, Text: "我们下周三下午两点准时发布版本并通知"},
				{ID: 3, SpeakerLabel: "[我]", Channel: "left", StartMs: 35_000, EndMs: 45_000, Text: "收到，我把生产环境变更工单和值班排期表提前准备好。"},
			},
		}
		ext := SessionInput{
			SessionID: "bean-readback-drop",
			StartedAt: base,
			EndedAt:   base.Add(5 * time.Minute),
			Segments: []Segment{
				{ID: 101, SpeakerLabel: "spk_remote", StartMs: 20_000, EndMs: 28_000, Text: "我们下周三下午两点准时发布核心版本并通知客户"},
				{ID: 102, SpeakerLabel: "spk_me", StartMs: 35_000, EndMs: 45_000, Text: "收到，我把生产环境变更工单和值班排期表提前准备好。"},
			},
		}
		res := Analyze(ext, []SessionInput{dual}, DefaultOptions())
		if !res.IsDuplicate {
			t.Fatalf("expected duplicate, got %+v", res)
		}
		if len(res.SelfSpeakerMatches) != 1 || res.SelfSpeakerMatches[0].SpeakerLabel != "spk_me" {
			t.Fatalf("remote readback with 4-char right-track ASR drop must not attribute spk_remote as self, got %+v", res.SelfSpeakerMatches)
		}
	})
}
