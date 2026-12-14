package stats

import (
	"cmp"
	"slices"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

const (
	SelfSpeakerLabel = "[我]"
	SelfDisplayName  = "我"
)

type SessionStats struct {
	TotalAudioDurationMs int64   `json:"total_audio_duration_ms"`
	TotalSpokenMs        int64   `json:"total_spoken_ms"`
	SelfTalkMs           int64   `json:"self_talk_ms"`
	SelfTalkRatio        float64 `json:"self_talk_ratio"`
	RemoteTalkMs         int64   `json:"remote_talk_ms"`
	SpeakerCount         int     `json:"speaker_count"`
	TurnCount            int     `json:"turn_count"`
	SegmentCount         int     `json:"segment_count"`
}

type SpeakerStats struct {
	SpeakerLabel   string
	DisplayName    string
	TalkDurationMs int64
	TurnCount      int
	TalkRatio      float64
}

type timeInterval struct {
	startMs int64
	endMs   int64
}

func Aggregate(audioDurationMs int64, segments []db.TranscriptSegment) (SessionStats, []SpeakerStats) {
	maxEndMs := max(int64(0), audioDurationMs)
	if len(segments) == 0 {
		return SessionStats{
			TotalAudioDurationMs: maxEndMs,
		}, nil
	}

	bySpeaker := make(map[string]*SpeakerStats)
	intervalsBySpeaker := make(map[string][]timeInterval)
	var (
		totalTurns  int
		prevSpeaker string
	)

	for _, seg := range segments {
		label := seg.SpeakerLabel
		if label == "" {
			label = "spk_0"
		}
		startMs := max(int64(0), seg.StartMs)
		endMs := max(startMs, seg.EndMs)
		if endMs > maxEndMs {
			maxEndMs = endMs
		}

		sp, ok := bySpeaker[label]
		if !ok {
			displayName := ""
			if label == SelfSpeakerLabel {
				displayName = SelfDisplayName
			}
			sp = &SpeakerStats{
				SpeakerLabel: label,
				DisplayName:  displayName,
			}
			bySpeaker[label] = sp
		}

		if endMs > startMs {
			intervalsBySpeaker[label] = append(intervalsBySpeaker[label], timeInterval{
				startMs: startMs,
				endMs:   endMs,
			})
		}
		if label != prevSpeaker {
			sp.TurnCount++
			totalTurns++
			prevSpeaker = label
		}
	}

	var (
		totalSpokenMs int64
		selfTalkMs    int64
		remoteTalkMs  int64
	)
	for label, sp := range bySpeaker {
		durMs := unionDurationMs(intervalsBySpeaker[label])
		sp.TalkDurationMs = durMs
		totalSpokenMs += durMs
		if label == SelfSpeakerLabel {
			selfTalkMs += durMs
		} else {
			remoteTalkMs += durMs
		}
	}

	speakers := make([]SpeakerStats, 0, len(bySpeaker))
	for _, sp := range bySpeaker {
		if totalSpokenMs > 0 {
			sp.TalkRatio = float64(sp.TalkDurationMs) / float64(totalSpokenMs)
		}
		speakers = append(speakers, *sp)
	}

	slices.SortFunc(speakers, func(a, b SpeakerStats) int {
		if a.SpeakerLabel == SelfSpeakerLabel && b.SpeakerLabel != SelfSpeakerLabel {
			return -1
		}
		if b.SpeakerLabel == SelfSpeakerLabel && a.SpeakerLabel != SelfSpeakerLabel {
			return 1
		}
		if c := cmp.Compare(b.TalkDurationMs, a.TalkDurationMs); c != 0 {
			return c
		}
		return cmp.Compare(a.SpeakerLabel, b.SpeakerLabel)
	})

	var selfRatio float64
	if totalSpokenMs > 0 {
		selfRatio = float64(selfTalkMs) / float64(totalSpokenMs)
	}

	return SessionStats{
		TotalAudioDurationMs: maxEndMs,
		TotalSpokenMs:        totalSpokenMs,
		SelfTalkMs:           selfTalkMs,
		SelfTalkRatio:        selfRatio,
		RemoteTalkMs:         remoteTalkMs,
		SpeakerCount:         len(speakers),
		TurnCount:            totalTurns,
		SegmentCount:         len(segments),
	}, speakers
}

func unionDurationMs(intervals []timeInterval) int64 {
	if len(intervals) == 0 {
		return 0
	}
	slices.SortFunc(intervals, func(a, b timeInterval) int {
		if c := cmp.Compare(a.startMs, b.startMs); c != 0 {
			return c
		}
		return cmp.Compare(a.endMs, b.endMs)
	})

	var total int64
	curStart := intervals[0].startMs
	curEnd := intervals[0].endMs
	for _, iv := range intervals[1:] {
		if iv.startMs <= curEnd {
			curEnd = max(curEnd, iv.endMs)
			continue
		}
		total += curEnd - curStart
		curStart = iv.startMs
		curEnd = iv.endMs
	}
	total += curEnd - curStart
	return total
}

func ToDBSessionSpeakers(sessionID string, speakers []SpeakerStats, updatedAt string) []db.SessionSpeaker {
	if len(speakers) == 0 {
		return nil
	}
	out := make([]db.SessionSpeaker, len(speakers))
	for i, sp := range speakers {
		out[i] = db.SessionSpeaker{
			SessionID:      sessionID,
			SpeakerLabel:   sp.SpeakerLabel,
			DisplayName:    sp.DisplayName,
			IsSelf:         sp.SpeakerLabel == SelfSpeakerLabel,
			TalkDurationMs: sp.TalkDurationMs,
			TurnCount:      sp.TurnCount,
			TalkRatio:      sp.TalkRatio,
			UpdatedAt:      updatedAt,
		}
	}
	return out
}

func ApplySelfStatsFromSessionSpeakers(base SessionStats, speakers []db.SessionSpeaker) SessionStats {
	if len(speakers) == 0 {
		return base
	}
	var (
		selfMs   int64
		remoteMs int64
	)
	for _, sp := range speakers {
		dur := max(int64(0), sp.TalkDurationMs)
		if sp.IsSelf || sp.SpeakerLabel == SelfSpeakerLabel {
			selfMs += dur
		} else {
			remoteMs += dur
		}
	}
	spoken := selfMs + remoteMs
	if spoken == 0 {
		return base
	}
	base.SelfTalkMs = selfMs
	base.RemoteTalkMs = remoteMs
	base.SelfTalkRatio = float64(selfMs) / float64(spoken)
	return base
}
