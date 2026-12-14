package pipeline

import (
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

func TestBuildSummaryOutputProtectsHighConfidenceSessionsFromNoiseMisclassification(t *testing.T) {
	now := "2026-12-14T12:00:00Z"
	noiseRes := provider.SummarizeResult{
		TitleSuggestion: "疑似背景音",
		Kind:            db.SessionKindMediaOrNoise,
		Summary:         "背景语音片段。",
	}

	cases := []struct {
		name           string
		sess           db.Session
		speakers       []stats.SpeakerStats
		wantKind       string
		wantDraftCount int
	}{
		{
			name:           "desktop macos refuses media_or_noise",
			sess:           db.Session{ID: "s1", SourceType: "desktop_macos", Kind: db.SessionKindMeeting},
			speakers:       []stats.SpeakerStats{{SpeakerLabel: "spk_0", TalkDurationMs: 5000, TurnCount: 1}},
			wantKind:       db.SessionKindMeeting,
			wantDraftCount: 1,
		},
		{
			name:           "desktop windows refuses media_or_noise even if prior kind was noise",
			sess:           db.Session{ID: "s2", SourceType: "desktop_windows", Kind: db.SessionKindMediaOrNoise},
			speakers:       []stats.SpeakerStats{{SpeakerLabel: "spk_0", TalkDurationMs: 5000, TurnCount: 1}},
			wantKind:       db.SessionKindMeeting,
			wantDraftCount: 1,
		},
		{
			name:           "phone call refuses media_or_noise",
			sess:           db.Session{ID: "s3", SourceType: "phone_call", Kind: db.SessionKindConversation},
			speakers:       []stats.SpeakerStats{{SpeakerLabel: "spk_0", TalkDurationMs: 5000, TurnCount: 1}},
			wantKind:       db.SessionKindConversation,
			wantDraftCount: 1,
		},
		{
			name:           "known meeting app refuses media_or_noise",
			sess:           db.Session{ID: "s4", SourceType: "manual_import", SourceApp: "feishu", Kind: db.SessionKindMeeting},
			speakers:       []stats.SpeakerStats{{SpeakerLabel: "spk_0", TalkDurationMs: 5000, TurnCount: 1}},
			wantKind:       db.SessionKindMeeting,
			wantDraftCount: 1,
		},
		{
			name:           "session with self speaker track refuses media_or_noise",
			sess:           db.Session{ID: "s5", SourceType: "offline_bean", Kind: db.SessionKindConversation},
			speakers:       []stats.SpeakerStats{{SpeakerLabel: stats.SelfSpeakerLabel, TalkDurationMs: 3000, TurnCount: 1}},
			wantKind:       db.SessionKindConversation,
			wantDraftCount: 1,
		},
		{
			name:           "offline bean without self track allows media_or_noise and drops drafts",
			sess:           db.Session{ID: "s6", SourceType: "offline_bean", SourceApp: "plaud", Kind: db.SessionKindConversation},
			speakers:       []stats.SpeakerStats{{SpeakerLabel: "spk_0", TalkDurationMs: 12000, TurnCount: 2}},
			wantKind:       db.SessionKindMediaOrNoise,
			wantDraftCount: 0,
		},
	}

	for _, tc := range cases {
		out, err := BuildSummaryOutput(tc.sess, tc.speakers, noiseRes, now)
		if err != nil {
			t.Fatalf("%s: BuildSummaryOutput error: %v", tc.name, err)
		}
		if out.Kind != tc.wantKind {
			t.Errorf("%s: Kind = %q, want %q", tc.name, out.Kind, tc.wantKind)
		}
		if len(out.Drafts) != tc.wantDraftCount {
			t.Errorf("%s: len(Drafts) = %d, want %d", tc.name, len(out.Drafts), tc.wantDraftCount)
		}
	}
}
