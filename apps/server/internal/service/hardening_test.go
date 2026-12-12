package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestGetTranscriptPageFromMsMonotonicAndTerminates(t *testing.T) {
	ctx := t.Context()

	cases := []struct {
		name           string
		seg2Start      int64
		seg2End        int64
		expectNextFrom bool
	}{
		{name: "touching_5000", seg2Start: 5000, seg2End: 10000, expectNextFrom: true},
		{name: "overlapping_4500", seg2Start: 4500, seg2End: 10000, expectNextFrom: true},
		{name: "simultaneous_extending_0", seg2Start: 0, seg2End: 6000, expectNextFrom: true},
		{name: "simultaneous_identical_0", seg2Start: 0, seg2End: 5000, expectNextFrom: false},
		{name: "disjoint_5001", seg2Start: 5001, seg2End: 10000, expectNextFrom: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _ := setupServiceTest(t)
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
				VALUES ('s-pg', '分页边界', 'desktop_macos', 'zoom', '2026-12-12T08:00:00Z', '2026-12-12T08:30:00Z', 1800000, 'done', '2026-12-12T08:30:00Z', '2026-12-12T08:30:00Z')
			`); err != nil {
				t.Fatalf("seed session: %v", err)
			}

			txt := strings.Repeat("测试对话段落", 30) // 180 runes -> 2 segs = 360 > 200 -> 2 pages
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
				VALUES
					('s-pg', 0, '[我]', 'left', 0, 5000, ?, 0.95, '2026-12-12T08:30:00Z'),
					('s-pg', 1, 'spk_1', 'right', ?, ?, ?, 0.95, '2026-12-12T08:30:00Z')
			`, txt, tc.seg2Start, tc.seg2End, txt); err != nil {
				t.Fatalf("seed segments: %v", err)
			}

			p1, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-pg", PageSize: 200})
			if err != nil {
				t.Fatalf("page 1: %v", err)
			}
			if p1.Page != 1 || p1.TotalPages != 2 || !p1.HasMore || p1.NextPage == nil || *p1.NextPage != 2 {
				t.Fatalf("unexpected page 1: %+v", p1)
			}

			if tc.expectNextFrom {
				if p1.NextFromMs == nil {
					t.Fatalf("expected non-nil NextFromMs for %s", tc.name)
				}
				p2, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
					SessionID: "s-pg",
					FromMs:    p1.NextFromMs,
					PageSize:  200,
				})
				if err != nil {
					t.Fatalf("page 2 via NextFromMs=%d: %v", *p1.NextFromMs, err)
				}
				if p2.Page != 2 || p2.HasMore {
					t.Fatalf("following NextFromMs=%d returned page=%d has_more=%v (expected page=2, has_more=false)", *p1.NextFromMs, p2.Page, p2.HasMore)
				}
			} else {
				if p1.NextFromMs != nil {
					t.Fatalf("expected nil NextFromMs when page 2 has identical [0,5000] bounds, got %d", *p1.NextFromMs)
				}
			}

			// NextPage must always reach page 2.
			p2ByPage, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
				SessionID: "s-pg",
				Page:      p1.NextPage,
				PageSize:  200,
			})
			if err != nil || p2ByPage.Page != 2 || p2ByPage.HasMore {
				t.Fatalf("NextPage failed: (%+v, %v)", p2ByPage, err)
			}
		})
	}
}

func TestGetTranscriptPageSplits3000RuneSegmentAndMatchesOverview(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-long', '超长单段测试', 'desktop_macos', 'feishu', '2026-12-12T08:00:00Z', '2026-12-12T08:30:00Z', 1800000, 'done', '2026-12-12T08:30:00Z', '2026-12-12T08:30:00Z')
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// 3000-rune segment composed of 300 sentences of 10 runes each.
	sentence := "这是十个字的句子。" // 9 runes
	longText := strings.Repeat(sentence+"！", 300) // 3000 runes
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s-long', 0, '[我]', 'left', 1000, 90000, ?, 0.98, '2026-12-12T08:30:00Z')
	`, longText); err != nil {
		t.Fatalf("seed 3000-rune segment: %v", err)
	}

	// 1. With page_size=500, every page must be <= 500 runes and reconstruct exact text.
	var rebuilt strings.Builder
	pageNum := 1
	for {
		out, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
			SessionID: "s-long",
			Page:      new(pageNum),
			PageSize:  500,
		})
		if err != nil {
			t.Fatalf("GetTranscriptPage page %d: %v", pageNum, err)
		}
		if out.TotalPages < 6 {
			t.Fatalf("expected >= 6 pages for 3000 runes at page_size=500, got %d", out.TotalPages)
		}
		pageRunes := 0
		for _, e := range out.Entries {
			if !utf8.ValidString(e.Text) {
				t.Fatalf("page %d produced invalid UTF-8", pageNum)
			}
			if e.StartMs != 1000 || e.EndMs != 90000 || e.SpeakerLabel != "[我]" {
				t.Fatalf("page %d lost segment metadata: %+v", pageNum, e)
			}
			pageRunes += utf8.RuneCountInString(e.Text)
			rebuilt.WriteString(e.Text)
		}
		if pageRunes > 500 {
			t.Fatalf("page %d exceeded 500-rune budget: got %d runes", pageNum, pageRunes)
		}
		if !out.HasMore {
			break
		}
		pageNum = *out.NextPage
	}
	if rebuilt.String() != longText {
		t.Fatalf("rebuilt text mismatch: got %d runes, want %d runes", utf8.RuneCountInString(rebuilt.String()), utf8.RuneCountInString(longText))
	}

	// 2. GetSessionOverview.TranscriptTotalPages must match default GetTranscriptPage TotalPages.
	ov, err := svc.GetSessionOverview(ctx, "s-long")
	if err != nil {
		t.Fatalf("GetSessionOverview: %v", err)
	}
	defPage, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-long"})
	if err != nil {
		t.Fatalf("GetTranscriptPage default: %v", err)
	}
	if ov.TranscriptTotalPages != defPage.TotalPages || ov.TranscriptTotalPages < 9 {
		t.Fatalf("overview total pages (%d) != transcript default total pages (%d)", ov.TranscriptTotalPages, defPage.TotalPages)
	}
}

func TestVoiceStatsPrecisionTagsAndCompletedTodos(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, action_items_json, tags_json, created_at, updated_at)
		VALUES (
			's-subsec', '精准时间窗测试', 'desktop_macos', 'tencent_meeting',
			'2026-12-12T09:00:00.500Z', '2026-12-12T09:30:00.500Z', 1800000, 'done',
			'[{"task":"已完成事项","completed":true},{"task":"未完成事项","completed":false}]',
			'[" 预算 ", "预算", "周会"]',
			'2026-12-12T09:30:00.500Z', '2026-12-12T09:30:00.500Z'
		)
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// 1. Sub-second precision preserved in From/To so replay matches identically.
	st1, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period: "custom",
		From:   "2026-12-12T08:00:00.250Z",
		To:     "2026-12-12T09:00:00.750Z",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats subsec: %v", err)
	}
	if st1.SessionCount != 1 {
		t.Fatalf("expected 1 session in subsec window, got %+v", st1)
	}
	stReplay, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period: "custom",
		From:   st1.From,
		To:     st1.To,
	})
	if err != nil {
		t.Fatalf("GetVoiceStats replay: %v", err)
	}
	if stReplay.SessionCount != st1.SessionCount {
		t.Fatalf("replaying output From=%s To=%s gave count=%d, want %d", st1.From, st1.To, stReplay.SessionCount, st1.SessionCount)
	}

	// 2. Action items completed count reported alongside total.
	if st1.ActionItemsTotal != 2 || st1.ActionItemsCompleted != 1 {
		t.Fatalf("expected action_items_total=2 action_items_completed=1, got %+v", st1)
	}

	// 3. Duplicate/whitespace tags count once in TopTags AND match ListSessions(Tag: "预算").
	budgetCount := 0
	for _, tc := range st1.TopTags {
		if tc.Tag == "预算" {
			budgetCount = tc.Count
		}
	}
	listed, err := svc.ListSessions(ctx, ListSessionsInput{Tag: "预算"})
	if err != nil {
		t.Fatalf("ListSessions tag=预算: %v", err)
	}
	if budgetCount != 1 || len(listed.Sessions) != 1 {
		t.Fatalf("tag projection mismatch: stats budgetCount=%d list_sessions=%d", budgetCount, len(listed.Sessions))
	}
}

func TestDraftUpdateSummaryClearConclusionsNullRejectionAndTodoDiff(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, key_conclusions_json, action_items_json, created_at, updated_at)
		VALUES (
			's-draft', '原标题', 'desktop_macos', 'feishu',
			'2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done',
			'旧摘要', '["错误结论1","错误结论2"]', '[{"task":"提交","owner":"张三","deadline":"周五"}]',
			'2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z'
		)
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// 1. Empty reason must be rejected.
	if _, err := svc.ProposeEditRawPayload(ctx, "s-draft", "update_title", []byte(`{"title":"新标题"}`), "   "); err == nil {
		t.Fatal("expected ValidationError for empty reason")
	}

	// 2. Null key_conclusions and null element inside key_conclusions must be rejected.
	for _, bad := range []string{
		`{"summary":"更新","key_conclusions":null}`,
		`{"summary":"更新","key_conclusions":[null]}`,
		`{"summary":null}`,
	} {
		if _, err := svc.ProposeEditRawPayload(ctx, "s-draft", "update_summary", []byte(bad), "测试校验"); err == nil {
			t.Fatalf("expected validation error for payload %s", bad)
		}
	}

	// 3. Explicit empty key_conclusions: [] must actually clear key_conclusions_json on ApproveDraft.
	clearDraft, err := svc.ProposeEditRawPayload(ctx, "s-draft", "update_summary", []byte(`{"summary":"清空结论后的摘要","key_conclusions":[]}`), "清空错误结论")
	if err != nil {
		t.Fatalf("ProposeEdit clear key_conclusions: %v", err)
	}
	if !strings.Contains(clearDraft.DiffPreview, "key_conclusions: 0") {
		t.Fatalf("unexpected diff preview: %q", clearDraft.DiffPreview)
	}
	if _, err := svc.ApproveDraft(ctx, clearDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft clear key_conclusions: %v", err)
	}
	ov, err := svc.GetSessionOverview(ctx, "s-draft")
	if err != nil {
		t.Fatalf("GetSessionOverview: %v", err)
	}
	if ov.Summary != "清空结论后的摘要" || len(ov.KeyConclusions) != 0 {
		t.Fatalf("expected cleared key_conclusions, got summary=%q key_conclusions=%v", ov.Summary, ov.KeyConclusions)
	}

	// 4. update_todos diff_preview must show owner, deadline, and completed changes.
	todoDraft, err := svc.ProposeEditRawPayload(ctx, "s-draft", "update_todos", []byte(`{
		"action_items":[{"task":"提交","owner":"张三","deadline":"周六","completed":true}]
	}`), "更新截止时间并标记完成")
	if err != nil {
		t.Fatalf("ProposeEdit update_todos: %v", err)
	}
	if !strings.Contains(todoDraft.DiffPreview, "周五 -> 周六") || !strings.Contains(todoDraft.DiffPreview, "completed: false -> true") {
		t.Fatalf("diff_preview missing deadline/completed changes: %q", todoDraft.DiffPreview)
	}
	if _, err := svc.ApproveDraft(ctx, todoDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft update_todos: %v", err)
	}
	ov2, err := svc.GetSessionOverview(ctx, "s-draft")
	if err != nil {
		t.Fatalf("GetSessionOverview after todo approve: %v", err)
	}
	if len(ov2.ActionItems) != 1 || ov2.ActionItems[0].Deadline != "周六" || !ov2.ActionItems[0].Completed {
		t.Fatalf("unexpected action items after approve: %+v", ov2.ActionItems)
	}
}

func TestDraftStaleConflictAndVanishedSpeakerGhostRejection(t *testing.T) {
	ctx := t.Context()

	t.Run("StaleDraftsRejectedAcrossAllEditTypes", func(t *testing.T) {
		svc, store, _ := setupServiceTest(t)
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, key_conclusions_json, action_items_json, created_at, updated_at)
			VALUES (
				's-stale', '旧标题', 'desktop_macos', 'zoom',
				'2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done',
				'摘要', '["结论"]', '[{"task":"提交"}]',
				'2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z'
			)
		`); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES ('s-stale', 'spk_1', '张三', 10000, 2, 1.0, '2026-12-12T10:00:00Z')
		`); err != nil {
			t.Fatalf("seed speaker: %v", err)
		}

		pairs := []struct {
			editType string
			first    string
			second   string
		}{
			{"update_title", `{"title":"第一版"}`, `{"title":"第二版"}`},
			{"rename_speaker", `{"speaker_label":"spk_1","display_name":"甲"}`, `{"speaker_label":"spk_1","display_name":"乙"}`},
			{"update_summary", `{"summary":"第一版摘要"}`, `{"summary":"第二版摘要"}`},
			{"update_todos", `{"action_items":[{"task":"甲"}]}`, `{"action_items":[{"task":"乙"}]}`},
		}

		for _, tc := range pairs {
			d1, err := svc.ProposeEditRawPayload(ctx, "s-stale", tc.editType, []byte(tc.first), "first")
			if err != nil {
				t.Fatalf("propose first %s: %v", tc.editType, err)
			}
			d2, err := svc.ProposeEditRawPayload(ctx, "s-stale", tc.editType, []byte(tc.second), "second")
			if err != nil {
				t.Fatalf("propose second %s: %v", tc.editType, err)
			}
			if _, err := svc.ApproveDraft(ctx, d2.DraftID); err != nil {
				t.Fatalf("approve second %s: %v", tc.editType, err)
			}
			if _, err := svc.ApproveDraft(ctx, d1.DraftID); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected ErrConflict approving stale %s draft, got %v", tc.editType, err)
			}
		}

		ov, err := svc.GetSessionOverview(ctx, "s-stale")
		if err != nil {
			t.Fatalf("GetSessionOverview: %v", err)
		}
		if ov.Title != "第二版" || ov.Summary != "第二版摘要" || ov.ActionItems[0].Task != "乙" || ov.Speakers[0].DisplayName != "乙" {
			t.Fatalf("stale draft overwrote newer values: %+v", ov)
		}
	})

	t.Run("VanishedSpeakerLabelRejectedNoGhostSpeaker", func(t *testing.T) {
		svc, store, _ := setupServiceTest(t)
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-ghost', '重转写测试', 'desktop_macos', 'zoom', '2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done', '2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z')
		`); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES
				('s-ghost', '[我]', '我', 5000, 1, 0.5, '2026-12-12T10:00:00Z'),
				('s-ghost', 'spk_2', '', 5000, 1, 0.5, '2026-12-12T10:00:00Z')
		`); err != nil {
			t.Fatalf("seed speakers: %v", err)
		}

		draft, err := svc.ProposeEditRawPayload(ctx, "s-ghost", "rename_speaker", []byte(`{"speaker_label":"spk_2","display_name":"赵六"}`), "猜测姓名")
		if err != nil {
			t.Fatalf("ProposeEdit rename_speaker: %v", err)
		}

		// Simulate primary asset swap / re-transcription removing spk_2.
		if _, err := store.Writer().ExecContext(ctx, `DELETE FROM session_speakers WHERE session_id = 's-ghost' AND speaker_label = 'spk_2'`); err != nil {
			t.Fatalf("delete spk_2: %v", err)
		}

		if _, err := svc.ApproveDraft(ctx, draft.DraftID); !errors.Is(err, ErrConflict) {
			t.Fatalf("expected ErrConflict approving vanished speaker_label, got %v", err)
		}

		ov, err := svc.GetSessionOverview(ctx, "s-ghost")
		if err != nil {
			t.Fatalf("GetSessionOverview: %v", err)
		}
		for _, sp := range ov.Speakers {
			if sp.SpeakerLabel == "spk_2" {
				t.Fatalf("ghost speaker spk_2 was injected: %+v", ov.Speakers)
			}
		}
	})
}

type stubASRProvider struct {
	segs []provider.ASRSegment
}

func (s stubASRProvider) Transcribe(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
	return s.segs, nil
}

func TestNoLLMPipelinePreservesHumanApprovedSummaryAndBackfillsDuration(t *testing.T) {
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)

	// Write a dummy non-WAV audio file (probe cannot determine duration, and no duration_ms/ended_at hint).
	audioPath := filepath.Join(dataDir, "no-hint.mp3")
	audioBytes := []byte("fake-mp3-audio-payload-without-duration-hint")
	if err := os.WriteFile(audioPath, audioBytes, 0o600); err != nil {
		t.Fatalf("write audio: %v", err)
	}
	sum := sha256.Sum256(audioBytes)
	ingestOut, err := svc.IngestAudio(ctx, IngestAudioInput{
		FilePath: audioPath,
		Meta: map[string]any{
			"schema_version": "1.0",
			"source_type":    "phone_memo",
			"channel_layout": "mono_mixed",
			"codec":          "mp3",
			"started_at":     "2026-12-12T10:00:00Z",
			"sha256":         hex.EncodeToString(sum[:]),
		},
	})
	if err != nil {
		t.Fatalf("IngestAudio: %v", err)
	}

	// Human approves a summary & key_conclusions draft BEFORE no-LLM pipeline runs.
	sumDraft, err := svc.ProposeEditRawPayload(ctx, ingestOut.SessionID, "update_summary", []byte(`{
		"summary": "人工确认的会议摘要",
		"key_conclusions": ["核心结论A"]
	}`), "人工补充摘要")
	if err != nil {
		t.Fatalf("ProposeEdit summary: %v", err)
	}
	if _, err := svc.ApproveDraft(ctx, sumDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft summary: %v", err)
	}

	// Run pipeline worker with LLM == nil.
	worker, err := pipeline.NewWorker(pipeline.WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR: stubASRProvider{segs: []provider.ASRSegment{
			{StartMs: 0, EndMs: 900, Speaker: "spk_0", Text: "这是一段没有时长提示的语音测试。"},
		}},
		LLM:    nil,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    func() time.Time { return time.Date(2026, 12, 12, 10, 5, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("pipeline.NewWorker: %v", err)
	}
	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}

	// 1. Human-approved summary and key_conclusions must be preserved!
	ov, err := svc.GetSessionOverview(ctx, ingestOut.SessionID)
	if err != nil {
		t.Fatalf("GetSessionOverview: %v", err)
	}
	if ov.Summary != "人工确认的会议摘要" || len(ov.KeyConclusions) != 1 || ov.KeyConclusions[0] != "核心结论A" {
		t.Fatalf("no-LLM pipeline clobbered approved summary/conclusions: %+v", ov)
	}

	// 2. Duration backfilled from transcribed segments (900ms) across list_sessions, overview, and voice_stats!
	listOut, err := svc.ListSessions(ctx, ListSessionsInput{})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	statsOut, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "day"})
	if err != nil {
		t.Fatalf("GetVoiceStats: %v", err)
	}
	if ov.DurationMs != 900 || ov.Stats.TotalAudioDurationMs != 900 || len(listOut.Sessions) != 1 || listOut.Sessions[0].DurationMs != 900 || statsOut.TotalDurationMs != 900 {
		t.Fatalf("duration mismatch: overview=%d stats.audio=%d list=%d voice_stats=%d",
			ov.DurationMs, ov.Stats.TotalAudioDurationMs, listOut.Sessions[0].DurationMs, statsOut.TotalDurationMs)
	}
}
