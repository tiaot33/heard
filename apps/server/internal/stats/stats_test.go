package stats

import (
	"math"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestAggregateDualTrackStats(t *testing.T) {
	segments := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 4000, Text: "第一句"},
		{Seq: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 4200, EndMs: 6200, Text: "连续第二句"},
		{Seq: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 7000, EndMs: 13000, Text: "对方回应"},
		{Seq: 3, SpeakerLabel: "spk_1", Channel: "right", StartMs: 13500, EndMs: 17500, Text: "第三位同事补充"},
		{Seq: 4, SpeakerLabel: "[我]", Channel: "left", StartMs: 18000, EndMs: 22000, Text: "总结一下"},
	}

	sessStats, speakers := Aggregate(25000, segments)

	// Self: 4000 + 2000 + 4000 = 10000ms (2 turns)
	// spk_0: 6000ms (1 turn)
	// spk_1: 4000ms (1 turn)
	// Total spoken: 20000ms, total turns: 4
	if sessStats.TotalAudioDurationMs != 25000 {
		t.Errorf("TotalAudioDurationMs = %d, want 25000", sessStats.TotalAudioDurationMs)
	}
	if sessStats.TotalSpokenMs != 20000 {
		t.Errorf("TotalSpokenMs = %d, want 20000", sessStats.TotalSpokenMs)
	}
	if sessStats.SelfTalkMs != 10000 || sessStats.RemoteTalkMs != 10000 {
		t.Errorf("SelfTalkMs=%d RemoteTalkMs=%d, want 10000/10000", sessStats.SelfTalkMs, sessStats.RemoteTalkMs)
	}
	if math.Abs(sessStats.SelfTalkRatio-0.5) > 1e-9 {
		t.Errorf("SelfTalkRatio = %v, want 0.5", sessStats.SelfTalkRatio)
	}
	if sessStats.SpeakerCount != 3 || sessStats.TurnCount != 4 || sessStats.SegmentCount != 5 {
		t.Errorf("counts = (%d, %d, %d), want (3, 4, 5)", sessStats.SpeakerCount, sessStats.TurnCount, sessStats.SegmentCount)
	}

	if len(speakers) != 3 {
		t.Fatalf("len(speakers) = %d, want 3", len(speakers))
	}
	if speakers[0].SpeakerLabel != "[我]" || speakers[0].DisplayName != "我" || speakers[0].TurnCount != 2 || speakers[0].TalkDurationMs != 10000 {
		t.Fatalf("unexpected self speaker: %+v", speakers[0])
	}
	if speakers[1].SpeakerLabel != "spk_0" || speakers[1].DisplayName != "" || speakers[1].TurnCount != 1 || math.Abs(speakers[1].TalkRatio-0.3) > 1e-9 {
		t.Fatalf("unexpected spk_0: %+v", speakers[1])
	}
	if speakers[2].SpeakerLabel != "spk_1" || speakers[2].DisplayName != "" || speakers[2].TurnCount != 1 || math.Abs(speakers[2].TalkRatio-0.2) > 1e-9 {
		t.Fatalf("unexpected spk_1: %+v", speakers[2])
	}
}

func TestAggregateEmptySegments(t *testing.T) {
	sessStats, speakers := Aggregate(15000, nil)
	if sessStats.TotalAudioDurationMs != 15000 || sessStats.TotalSpokenMs != 0 || sessStats.SpeakerCount != 0 {
		t.Fatalf("unexpected empty stats: %+v", sessStats)
	}
	if len(speakers) != 0 {
		t.Fatalf("expected 0 speakers, got %d", len(speakers))
	}
}

func TestAggregateMergesOverlappingIntervalsPerSpeaker(t *testing.T) {
	segments := []db.TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 800, Text: "第一段"},
		{Seq: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 200, EndMs: 1000, Text: "重叠第二段"},
		{Seq: 2, SpeakerLabel: "spk_0", Channel: "right", StartMs: 500, EndMs: 1000, Text: "远端发言"},
	}

	sessStats, speakers := Aggregate(1000, segments)
	if sessStats.TotalAudioDurationMs != 1000 {
		t.Fatalf("TotalAudioDurationMs = %d, want 1000", sessStats.TotalAudioDurationMs)
	}
	if sessStats.SelfTalkMs != 1000 {
		t.Fatalf("SelfTalkMs = %d, want 1000 (union of 0..800 and 200..1000)", sessStats.SelfTalkMs)
	}
	if sessStats.RemoteTalkMs != 500 {
		t.Fatalf("RemoteTalkMs = %d, want 500", sessStats.RemoteTalkMs)
	}
	if sessStats.TotalSpokenMs != 1500 {
		t.Fatalf("TotalSpokenMs = %d, want 1500", sessStats.TotalSpokenMs)
	}
	if math.Abs(sessStats.SelfTalkRatio-(1000.0/1500.0)) > 1e-6 {
		t.Fatalf("SelfTalkRatio = %v, want %v", sessStats.SelfTalkRatio, 1000.0/1500.0)
	}
	if len(speakers) != 2 || speakers[0].TalkDurationMs != 1000 || speakers[1].TalkDurationMs != 500 {
		t.Fatalf("unexpected speakers: %+v", speakers)
	}
}
