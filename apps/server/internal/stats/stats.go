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

func Aggregate(audioDurationMs int64, segments []db.TranscriptSegment) (SessionStats, []SpeakerStats) {
	maxEndMs := max(int64(0), audioDurationMs)
	if len(segments) == 0 {
		return SessionStats{
			TotalAudioDurationMs: maxEndMs,
		}, nil
	}

	bySpeaker := make(map[string]*SpeakerStats)
	var (
		totalSpokenMs int64
		selfTalkMs    int64
		remoteTalkMs  int64
		totalTurns    int
		prevSpeaker   string
	)

	for _, seg := range segments {
		label := seg.SpeakerLabel
		if label == "" {
			label = "spk_0"
		}
		if seg.EndMs > maxEndMs {
			maxEndMs = seg.EndMs
		}
		durMs := max(int64(0), seg.EndMs-seg.StartMs)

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

		sp.TalkDurationMs += durMs
		if label != prevSpeaker {
			sp.TurnCount++
			totalTurns++
			prevSpeaker = label
		}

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
			TalkDurationMs: sp.TalkDurationMs,
			TurnCount:      sp.TurnCount,
			TalkRatio:      sp.TalkRatio,
			UpdatedAt:      updatedAt,
		}
	}
	return out
}
