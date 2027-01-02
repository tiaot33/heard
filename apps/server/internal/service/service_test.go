package service

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func setupServiceTest(t *testing.T) (*Service, *db.Store, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time {
		return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	}
	return svc, store, dataDir
}

func hashTranscriptSegmentsTable(t *testing.T, store *db.Store) string {
	t.Helper()
	rows, err := store.Reader().QueryContext(t.Context(), `
		SELECT id, session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at
		FROM transcript_segments
		ORDER BY id ASC
	`)
	if err != nil {
		t.Fatalf("query transcript_segments for hash: %v", err)
	}
	defer rows.Close()

	h := sha256.New()
	for rows.Next() {
		var (
			id, startMs, endMs                                      int64
			seq                                                     int
			conf                                                    float64
			sessID, assetID, speakerLabel, channel, text, createdAt string
		)
		if err := rows.Scan(&id, &sessID, &assetID, &seq, &speakerLabel, &channel, &startMs, &endMs, &text, &conf, &createdAt); err != nil {
			t.Fatalf("scan transcript_segments row: %v", err)
		}
		fmt.Fprintf(h, "%d|%s|%s|%d|%s|%s|%d|%d|%s|%.6f|%s\n",
			id, sessID, assetID, seq, speakerLabel, channel, startMs, endMs, text, conf, createdAt)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate transcript_segments rows: %v", err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestListSessionsCursorPaginationAndFilters(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	longSummary := strings.Repeat("会议纪要核心摘要内容", 25)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES
			('s1', 'A', 'desktop_macos', 'tencent_meeting', '2026-12-10T10:00:00Z', '2026-12-10T10:30:00Z', 1800000, 'done', ?, '["预算","报价"]', '2026-12-10T10:30:00Z', '2026-12-10T10:30:00Z'),
			('s2', 'B', 'desktop_macos', 'tencent_meeting', '2026-12-11T10:00:00Z', '2026-12-11T10:30:00Z', 1800000, 'done', '短摘要', '["预算"]', '2026-12-11T10:30:00Z', '2026-12-11T10:30:00Z'),
			('s3', 'C', 'desktop_windows', 'feishu', '2026-12-12T10:00:00Z', '2026-12-12T10:30:00Z', 1800000, 'done', '飞书会议摘要', '["架构"]', '2026-12-12T10:30:00Z', '2026-12-12T10:30:00Z')
	`, longSummary); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	page1, err := svc.ListSessions(ctx, ListSessionsInput{Limit: 2})
	if err != nil {
		t.Fatalf("ListSessions page1: %v", err)
	}
	if len(page1.Sessions) != 2 || !page1.HasMore || page1.NextCursor == "" {
		t.Fatalf("unexpected page1: %+v", page1)
	}
	if page1.Sessions[0].SessionID != "s3" || page1.Sessions[1].SessionID != "s2" {
		t.Fatalf("unexpected order on page1: %+v", page1.Sessions)
	}

	page2, err := svc.ListSessions(ctx, ListSessionsInput{Limit: 2, Cursor: page1.NextCursor})
	if err != nil {
		t.Fatalf("ListSessions page2: %v", err)
	}
	if len(page2.Sessions) != 1 || page2.HasMore || page2.NextCursor != "" {
		t.Fatalf("unexpected page2: %+v", page2)
	}
	if page2.Sessions[0].SessionID != "s1" {
		t.Fatalf("expected s1 on page2, got %+v", page2.Sessions[0])
	}
	if utf8.RuneCountInString(page2.Sessions[0].SummaryPreview) > summaryPreviewMaxRunes+3 || !strings.HasSuffix(page2.Sessions[0].SummaryPreview, "...") {
		t.Fatalf("expected truncated summary_preview, got %q", page2.Sessions[0].SummaryPreview)
	}

	byTag, err := svc.ListSessions(ctx, ListSessionsInput{Tag: "预算"})
	if err != nil {
		t.Fatalf("ListSessions by tag: %v", err)
	}
	if len(byTag.Sessions) != 2 || byTag.Sessions[0].SessionID != "s2" || byTag.Sessions[1].SessionID != "s1" {
		t.Fatalf("unexpected tag filter output: %+v", byTag.Sessions)
	}

	// Verify unknown source_app and speaker_id filters work identically across ListSessions and SearchMemories.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, tags_json, created_at, updated_at)
		VALUES ('s4', '未标注录音', 'offline_bean', '', '2026-12-13T10:00:00Z', '2026-12-13T10:30:00Z', 1800000, 'done', '录音豆会议纪要', '[]', '2026-12-13T10:30:00Z', '2026-12-13T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed s4: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-zhou', '周叙言', 0, '2026-12-13T10:30:00Z', '2026-12-13T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed speaker spk-zhou: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('s4', 'spk_0', 'spk-zhou', '周叙言', 600000, 2, 0.5, '2026-12-13T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed session_speakers s4: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s4', 0, 'spk_0', 'mono', 0, 5000, '这是周叙言关于未标注录音豆的讨论。', 0.95, '2026-12-13T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed transcript_segments s4: %v", err)
	}

	unknownList, err := svc.ListSessions(ctx, ListSessionsInput{SourceApp: "unknown"})
	if err != nil {
		t.Fatalf("ListSessions unknown source_app: %v", err)
	}
	if len(unknownList.Sessions) != 1 || unknownList.Sessions[0].SessionID != "s4" {
		t.Fatalf("unexpected unknown source_app list: %+v", unknownList.Sessions)
	}

	bySpeakerID, err := svc.ListSessions(ctx, ListSessionsInput{Speaker: "spk-zhou"})
	if err != nil {
		t.Fatalf("ListSessions by speaker_id: %v", err)
	}
	if len(bySpeakerID.Sessions) != 1 || bySpeakerID.Sessions[0].SessionID != "s4" {
		t.Fatalf("unexpected speaker_id list: %+v", bySpeakerID.Sessions)
	}

	searchRes, err := svc.SearchMemories(ctx, SearchMemoriesInput{
		Query:     "录音豆",
		SourceApp: "unknown",
		Speaker:   "spk-zhou",
	})
	if err != nil {
		t.Fatalf("SearchMemories with unknown source_app and speaker_id: %v", err)
	}
	if len(searchRes.Results) != 1 || searchRes.Results[0].SessionID != "s4" {
		t.Fatalf("unexpected searchRes: %+v", searchRes.Results)
	}
}

func TestTranscriptPaginationUTF8BoundariesAndFromMs(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-page', '分页测试', 'desktop_macos', 'tencent_meeting', '2026-12-12T08:00:00Z', '2026-12-12T08:30:00Z', 1800000, 'done', '2026-12-12T08:30:00Z', '2026-12-12T08:30:00Z')
	`); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('s-page', 'spk_1', '张三', 12000, 3, 0.6, '2026-12-12T08:30:00Z')
	`); err != nil {
		t.Fatalf("insert speaker: %v", err)
	}

	seg120 := strings.Repeat("中文语音测试", 20)
	giant600 := strings.Repeat("超长段落测试", 100)

	stmt, err := store.Writer().PrepareContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s-page', ?, ?, 'right', ?, ?, ?, 0.95, '2026-12-12T08:30:00Z')
	`)
	if err != nil {
		t.Fatalf("prepare insert segments: %v", err)
	}
	defer stmt.Close()

	rowsData := []struct {
		speaker string
		startMs int64
		endMs   int64
		text    string
	}{
		{"[我]", 0, 5000, seg120},
		{"spk_1", 5000, 10000, seg120},
		{"spk_1", 10000, 20000, giant600},
		{"[我]", 20000, 25000, seg120},
	}
	for i, r := range rowsData {
		if _, err := stmt.ExecContext(ctx, i, r.speaker, r.startMs, r.endMs, r.text); err != nil {
			t.Fatalf("insert seg %d: %v", i, err)
		}
	}

	p1, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-page", PageSize: 50})
	if err != nil {
		t.Fatalf("GetTranscriptPage clamped min: %v", err)
	}
	if p1.Page != 1 || p1.TotalPages != 6 || !p1.HasMore || p1.NextPage == nil || *p1.NextPage != 2 || p1.NextFromMs == nil || *p1.NextFromMs != 5000 {
		t.Fatalf("unexpected clamped-min page1: %+v", p1)
	}
	if len(p1.Entries) != 1 || p1.Entries[0].Text != seg120 {
		t.Fatalf("expected full unsplit seg0, got %+v", p1.Entries)
	}

	pMax, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-page", PageSize: 9999})
	if err != nil {
		t.Fatalf("GetTranscriptPage clamped max: %v", err)
	}
	if pMax.TotalPages != 3 || len(pMax.Entries) != 2 {
		t.Fatalf("expected 3 pages with 2 entries on page 1, got %+v", pMax)
	}
	if pMax.Entries[1].Speaker != "张三" || pMax.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("expected speaker display_name projection, got %+v", pMax.Entries[1])
	}

	pJump, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-page", FromMs: new(int64(15000)), PageSize: 500})
	if err != nil {
		t.Fatalf("GetTranscriptPage from_ms: %v", err)
	}
	if pJump.Page != 2 || len(pJump.Entries) != 1 || utf8.RuneCountInString(pJump.Entries[0].Text) != 500 || !utf8.ValidString(pJump.Entries[0].Text) {
		t.Fatalf("unexpected from_ms jump page: %+v", pJump)
	}
	p3, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-page", Page: new(3), PageSize: 500})
	if err != nil {
		t.Fatalf("GetTranscriptPage page 3: %v", err)
	}
	if len(p3.Entries) != 2 || pJump.Entries[0].Text+p3.Entries[0].Text != giant600 {
		t.Fatalf("split giant segment did not reconstruct identically")
	}
}

func TestVoiceStatsAggregation(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, tags_json, created_at, updated_at)
		VALUES
			('vs1', '周会', 'desktop_macos', 'tencent_meeting', '2026-12-10T10:00:00Z', '2026-12-10T11:00:00Z', 3600000, 'done', '["预算","周会"]', '2026-12-10T11:00:00Z', '2026-12-10T11:00:00Z'),
			('vs2', '同步', 'desktop_windows', 'feishu', '2026-12-11T10:00:00Z', '2026-12-11T10:30:00Z', 1800000, 'done', '["预算","架构"]', '2026-12-11T10:30:00Z', '2026-12-11T10:30:00Z'),
			('vs-old', '上月', 'phone_memo', '', '2026-10-01T10:00:00Z', '2026-10-01T10:30:00Z', 1800000, 'done', '["旧标签"]', '2026-10-01T10:30:00Z', '2026-10-01T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed stats sessions: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('vs1', '[我]', '我', 1000000, 12, 0.4, '2026-12-10T11:00:00Z'),
			('vs1', 'spk_1', '张三', 1500000, 15, 0.6, '2026-12-10T11:00:00Z'),
			('vs2', '[我]', '我', 500000, 6, 0.5, '2026-12-11T10:30:00Z'),
			('vs2', 'spk_0', '李四', 500000, 7, 0.5, '2026-12-11T10:30:00Z')
	`); err != nil {
		t.Fatalf("seed stats speakers: %v", err)
	}

	out, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "week"})
	if err != nil {
		t.Fatalf("GetVoiceStats week: %v", err)
	}
	if out.SessionCount != 2 || out.TotalDurationMs != 5400000 || out.TotalTurns != 40 {
		t.Fatalf("unexpected voice stats totals: %+v", out)
	}
	if out.SelfTalkDurationMs != 1500000 || out.RemoteTalkDuration != 2000000 {
		t.Fatalf("unexpected talk durations: %+v", out)
	}
	if len(out.TopTags) == 0 || out.TopTags[0].Tag != "预算" || out.TopTags[0].Count != 2 {
		t.Fatalf("unexpected top tags: %+v", out.TopTags)
	}
	if out.BySourceApp["tencent_meeting"].SessionCount != 1 || out.BySourceApp["feishu"].SessionCount != 1 {
		t.Fatalf("unexpected by_source_app: %+v", out.BySourceApp)
	}
}

func TestProposeApproveRejectDraftKeepsTranscriptImmutable(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
		VALUES ('s-edit', '旧标题', 'desktop_macos', 'tencent_meeting', '2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done', '旧摘要', '2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('s-edit', '[我]', '我', 10000, 2, 0.5, '2026-12-12T10:00:00Z'),
			('s-edit', 'spk_1', '', 10000, 2, 0.5, '2026-12-12T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert speakers: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			('s-edit', 0, '[我]', 'left', 0, 5000, '你好请问你是哪位？', 0.98, '2026-12-12T10:00:00Z'),
			('s-edit', 1, 'spk_1', 'right', 5000, 10000, '你好，我是张三，负责这次方案报价。', 0.97, '2026-12-12T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert transcript_segments: %v", err)
	}

	beforeHash := hashTranscriptSegmentsTable(t, store)

	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-edit",
		EditType:  "rename_speaker",
		Payload:   map[string]any{"speaker_label": "[我]", "display_name": "我自己"},
		Reason:    "invalid",
	}); err == nil {
		t.Fatal("expected error when renaming [我]")
	}

	renameDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-edit",
		EditType:  "rename_speaker",
		Payload:   map[string]any{"speaker_label": "spk_1", "display_name": "张三"},
		Reason:    "说话人自我介绍为张三",
	})
	if err != nil {
		t.Fatalf("ProposeEdit rename_speaker: %v", err)
	}
	if renameDraft.Status != "pending_review" || !strings.Contains(renameDraft.DiffPreview, "张三") {
		t.Fatalf("unexpected rename draft: %+v", renameDraft)
	}

	titleDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-edit",
		EditType:  "update_title",
		Payload:   map[string]any{"title": "新标题"},
		Reason:    "补充标题",
	})
	if err != nil {
		t.Fatalf("ProposeEdit update_title: %v", err)
	}

	summaryDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-edit",
		EditType:  "update_summary",
		Payload:   map[string]any{"summary": "更新后的清晰摘要", "key_conclusions": []string{"结论一"}},
		Reason:    "润色纪要",
	})
	if err != nil {
		t.Fatalf("ProposeEdit update_summary: %v", err)
	}
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-edit",
		EditType:  "update_todos",
		Payload: map[string]any{
			"action_items": []map[string]any{
				{"task": "发送正式报价单", "owner": "张三", "deadline": "周五"},
			},
		},
		Reason: "补充待办",
	}); err == nil {
		t.Fatal("expected ValidationError for removed update_todos edit_type")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError for update_todos, got %T (%v)", err, err)
	}

	ovBefore, err := svc.GetSessionOverview(ctx, "s-edit")
	if err != nil {
		t.Fatalf("GetSessionOverview before review: %v", err)
	}
	if ovBefore.PendingDraftsCount != 3 || len(ovBefore.PendingDrafts) != 3 {
		t.Fatalf("pending drafts = (count=%d, len=%d), want (3, 3)", ovBefore.PendingDraftsCount, len(ovBefore.PendingDrafts))
	}

	if approved, err := svc.ApproveDraft(ctx, renameDraft.DraftID); err != nil || approved.Status != "approved" {
		t.Fatalf("ApproveDraft rename: (%+v, %v)", approved, err)
	}
	if _, err := svc.ApproveDraft(ctx, renameDraft.DraftID); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on re-approving draft, got %v", err)
	}
	if rejected, err := svc.RejectDraft(ctx, titleDraft.DraftID); err != nil || rejected.Status != "rejected" {
		t.Fatalf("RejectDraft title: (%+v, %v)", rejected, err)
	}
	if _, err := svc.ApproveDraft(ctx, summaryDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft summary: %v", err)
	}

	afterHash := hashTranscriptSegmentsTable(t, store)
	if beforeHash != afterHash {
		t.Fatalf("transcript_segments was mutated! before=%s after=%s", beforeHash, afterHash)
	}

	page, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-edit"})
	if err != nil {
		t.Fatalf("GetTranscriptPage after approve: %v", err)
	}
	if len(page.Entries) != 2 || page.Entries[1].Speaker != "张三" || page.Entries[1].SpeakerLabel != "spk_1" {
		t.Fatalf("unexpected projected transcript after rename_speaker approval: %+v", page.Entries)
	}

	ovAfter, err := svc.GetSessionOverview(ctx, "s-edit")
	if err != nil {
		t.Fatalf("GetSessionOverview after review: %v", err)
	}
	if ovAfter.Title != "旧标题" || ovAfter.Summary != "更新后的清晰摘要" || len(ovAfter.KeyConclusions) != 1 || ovAfter.PendingDraftsCount != 0 || len(ovAfter.PendingDrafts) != 0 || ovAfter.PendingDrafts == nil {
		t.Fatalf("unexpected session overview after draft review: %+v", ovAfter)
	}
}

func TestGetJobStatus(t *testing.T) {
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	audioBytes := makeMinimalTestWAV(1, 16000, 100, 0x71)
	sum := sha256.Sum256(audioBytes)
	res1, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(5000)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "sample.wav", bytes.NewReader(audioBytes))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	job, err := svc.GetJobStatus(ctx, res1.JobID)
	if err != nil {
		t.Fatalf("GetJobStatus: %v", err)
	}
	if job.JobID != res1.JobID || job.SessionID != res1.SessionID || job.Status != "queued" {
		t.Fatalf("unexpected GetJobStatus result: %+v", job)
	}

	if _, err := svc.GetJobStatus(ctx, "   "); err == nil {
		t.Fatal("expected ValidationError for empty job_id")
	}
	if _, err := svc.GetJobStatus(ctx, "missing-job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing job_id, got %v", err)
	}
}

func TestServiceHotwordsCRUDAndValidation(t *testing.T) {
	ctx := t.Context()
	svc, _, _ := setupServiceTest(t)

	initial, err := svc.ListHotwords(ctx)
	if err != nil {
		t.Fatalf("ListHotwords empty: %v", err)
	}
	if len(initial) != 0 {
		t.Fatalf("expected empty hotwords list, got %+v", initial)
	}

	if _, err := svc.AddHotwords(ctx, nil); err == nil {
		t.Fatal("expected ValidationError for empty AddHotwords")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	if _, err := svc.AddHotwords(ctx, []string{"bad\nterm"}); err == nil {
		t.Fatal("expected ValidationError for control char hotword")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	added, err := svc.AddHotwords(ctx, []string{" TiDB ", "OceanBase", "TiDB"})
	if err != nil {
		t.Fatalf("AddHotwords: %v", err)
	}
	if added.Added != 2 || added.Total != 2 || len(added.Hotwords) != 2 {
		t.Fatalf("unexpected AddHotwords output: %+v", added)
	}

	if _, err := svc.DeleteHotwords(ctx, nil); err == nil {
		t.Fatal("expected ValidationError for empty DeleteHotwords")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	if _, err := svc.DeleteHotwords(ctx, []string{"  "}); err == nil {
		t.Fatal("expected ValidationError for blank delete term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	if _, err := svc.DeleteHotwords(ctx, []string{"bad\nterm"}); err == nil {
		t.Fatal("expected ValidationError for control char delete term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	if _, err := svc.DeleteHotwords(ctx, []string{strings.Repeat("a", db.MaxHotwordRunes+1)}); err == nil {
		t.Fatal("expected ValidationError for overlong delete term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}

	del, err := svc.DeleteHotwords(ctx, []string{"TiDB", "UnknownTerm"})
	if err != nil {
		t.Fatalf("DeleteHotwords: %v", err)
	}
	if del.Deleted != 1 || del.Total != 1 || len(del.Hotwords) != 1 || del.Hotwords[0].Term != "OceanBase" {
		t.Fatalf("unexpected DeleteHotwords output: %+v", del)
	}
}

func TestServiceManageHotwords(t *testing.T) {
	ctx := t.Context()
	svc, _, _ := setupServiceTest(t)

	viewEmpty, err := svc.ManageHotwords(ctx, ManageHotwordsInput{})
	if err != nil || viewEmpty.Added != 0 || viewEmpty.Deleted != 0 || viewEmpty.Total != 0 || len(viewEmpty.Hotwords) != 0 {
		t.Fatalf("view-only empty = (%+v, %v)", viewEmpty, err)
	}

	added, err := svc.ManageHotwords(ctx, ManageHotwordsInput{
		Add: []string{"  TiDB ", "OceanBase", "TiDB"},
	})
	if err != nil || added.Added != 2 || added.Deleted != 0 || added.Total != 2 || len(added.Hotwords) != 2 {
		t.Fatalf("add-only = (%+v, %v)", added, err)
	}

	deleted, err := svc.ManageHotwords(ctx, ManageHotwordsInput{
		Delete: []string{" TiDB ", "NonExistent"},
	})
	if err != nil || deleted.Added != 0 || deleted.Deleted != 1 || deleted.Total != 1 || deleted.Hotwords[0].Term != "OceanBase" {
		t.Fatalf("delete-only = (%+v, %v)", deleted, err)
	}

	combined, err := svc.ManageHotwords(ctx, ManageHotwordsInput{
		Add:    []string{"Deepgram", "Anker", " Deepgram "},
		Delete: []string{"OceanBase"},
	})
	if err != nil || combined.Added != 2 || combined.Deleted != 1 || combined.Total != 2 {
		t.Fatalf("combined = (%+v, %v)", combined, err)
	}

	if _, err := svc.ManageHotwords(ctx, ManageHotwordsInput{Add: []string{"bad\nterm"}}); err == nil {
		t.Fatal("expected ValidationError for invalid add term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}
	if _, err := svc.ManageHotwords(ctx, ManageHotwordsInput{Delete: []string{"   "}}); err == nil {
		t.Fatal("expected ValidationError for blank delete term")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected *ValidationError, got %T (%v)", err, err)
	}
}

func TestProposeEditDuplicatePendingDraftDetectionAndInlineOverview(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
		VALUES ('s-dup', '原标题', 'desktop_macos', 'feishu', '2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done', '原摘要', '2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z')
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	d1, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_title",
		Payload:   map[string]any{"title": "新标题A"},
		Reason:    "第一次提议",
	})
	if err != nil {
		t.Fatalf("ProposeEdit d1: %v", err)
	}

	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_title",
		Payload:   map[string]any{"title": "  新标题A  "},
		Reason:    "重复提议",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate pending draft, got %v", err)
	}

	d2, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_title",
		Payload:   map[string]any{"title": "新标题B"},
		Reason:    "不同标题方案",
	})
	if err != nil {
		t.Fatalf("ProposeEdit distinct payload d2: %v", err)
	}

	ov, err := svc.GetSessionOverview(ctx, "s-dup")
	if err != nil {
		t.Fatalf("GetSessionOverview: %v", err)
	}
	if ov.PendingDraftsCount != 2 || len(ov.PendingDrafts) != 2 {
		t.Fatalf("expected 2 inline pending drafts, got count=%d len=%d", ov.PendingDraftsCount, len(ov.PendingDrafts))
	}

	if _, err := svc.RejectDraft(ctx, d1.DraftID); err != nil {
		t.Fatalf("RejectDraft d1: %v", err)
	}
	d1Again, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_title",
		Payload:   map[string]any{"title": "新标题A"},
		Reason:    "拒绝后重新提议",
	})
	if err != nil {
		t.Fatalf("ProposeEdit after rejection: %v", err)
	}

	if _, err := svc.ApproveDraft(ctx, d2.DraftID); err != nil {
		t.Fatalf("ApproveDraft d2: %v", err)
	}
	if _, err := svc.RejectDraft(ctx, d1Again.DraftID); err != nil {
		t.Fatalf("RejectDraft d1Again: %v", err)
	}

	ovEmpty, err := svc.GetSessionOverview(ctx, "s-dup")
	if err != nil {
		t.Fatalf("GetSessionOverview empty drafts: %v", err)
	}
	if ovEmpty.PendingDraftsCount != 0 || ovEmpty.PendingDrafts == nil || len(ovEmpty.PendingDrafts) != 0 {
		t.Fatalf("expected empty non-nil pending_drafts, got %+v", ovEmpty.PendingDrafts)
	}

	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_title",
		Payload:   map[string]any{"title": "新标题B"},
		Reason:    "审批后再提议",
	}); err != nil {
		t.Fatalf("ProposeEdit after approval should be allowed: %v", err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at)
		VALUES ('legacy-untrimmed-summary', 's-dup', 'update_summary', '{"summary":"报价","key_conclusions":[" 周五确认 "]}', 'diff', '旧版本草稿', 'pending_review', 'external', '2026-12-12T10:05:00Z')
	`); err != nil {
		t.Fatalf("seed legacy untrimmed summary draft: %v", err)
	}
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_summary",
		Payload:   map[string]any{"summary": "报价", "key_conclusions": []string{"周五确认"}},
		Reason:    "重复提议旧版纪要草稿",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict against legacy untrimmed summary draft, got %v", err)
	}

	longReason := strings.Repeat("长理由内容", 200)
	longTitle := strings.Repeat("标题", 200)
	longDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-dup",
		EditType:  "update_title",
		Payload:   map[string]any{"title": longTitle},
		Reason:    longReason,
	})
	if err != nil {
		t.Fatalf("ProposeEdit long draft: %v", err)
	}
	ovLong, err := svc.GetSessionOverview(ctx, "s-dup")
	if err != nil {
		t.Fatalf("GetSessionOverview long draft: %v", err)
	}
	foundLong := false
	for _, d := range ovLong.PendingDrafts {
		if d.DraftID == longDraft.DraftID {
			foundLong = true
			if len([]rune(d.Reason)) > maxInlinePendingDraftRunes+3 || !strings.HasSuffix(d.Reason, "...") {
				t.Fatalf("expected truncated inline reason, got len=%d", len([]rune(d.Reason)))
			}
			if len([]rune(d.DiffPreview)) > maxInlinePendingDraftRunes+3 || !strings.HasSuffix(d.DiffPreview, "...") {
				t.Fatalf("expected truncated inline diff_preview, got len=%d", len([]rune(d.DiffPreview)))
			}
		}
	}
	if !foundLong {
		t.Fatalf("long draft %q missing from inline pending_drafts", longDraft.DraftID)
	}
	fullDrafts, err := svc.ListDrafts(ctx, ListDraftsInput{SessionID: "s-dup", Status: "pending_review"})
	if err != nil {
		t.Fatalf("ListDrafts: %v", err)
	}
	for _, d := range fullDrafts {
		if d.DraftID == longDraft.DraftID && d.Reason != longReason {
			t.Fatalf("ListDrafts truncated full reason: got len=%d want %d", len(d.Reason), len(longReason))
		}
	}
}

func TestGetTranscriptPagePreservesRawTextWhenCorrected(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-corr', '错字校正测试', 'desktop_macos', 'feishu', '2026-12-12T09:00:00Z', '2026-12-12T09:10:00Z', 600000, 'done', '2026-12-12T09:10:00Z', '2026-12-12T09:10:00Z')
	`); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
		VALUES
			('s-corr', 0, '[我]', 'left', 0, 3000, '我们参考了飞数妙计的导出体验。', '我们参考了飞书妙记的导出体验。', 0.95, '2026-12-12T09:01:00Z'),
			('s-corr', 1, 'spk_0', 'right', 3500, 7000, '这段原话没有任何错别字。', '', 0.97, '2026-12-12T09:01:05Z'),
			('s-corr', 2, 'spk_0', 'right', 7500, 10000, '相同文本不应展示 raw_text。', '相同文本不应展示 raw_text。', 0.96, '2026-12-12T09:01:10Z')
	`); err != nil {
		t.Fatalf("insert segments: %v", err)
	}

	page, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s-corr"})
	if err != nil {
		t.Fatalf("GetTranscriptPage: %v", err)
	}
	if len(page.Entries) != 3 {
		t.Fatalf("len(entries) = %d, want 3", len(page.Entries))
	}
	if page.Entries[0].Text != "我们参考了飞书妙记的导出体验。" || page.Entries[0].RawText != "我们参考了飞数妙计的导出体验。" {
		t.Fatalf("entry[0] = %+v", page.Entries[0])
	}
	if page.Entries[1].Text != "这段原话没有任何错别字。" || page.Entries[1].RawText != "" {
		t.Fatalf("entry[1] = %+v", page.Entries[1])
	}
	if page.Entries[2].Text != "相同文本不应展示 raw_text。" || page.Entries[2].RawText != "" {
		t.Fatalf("entry[2] = %+v", page.Entries[2])
	}

	rawJSON, err := json.Marshal(page)
	if err != nil {
		t.Fatalf("marshal TranscriptPageOutput: %v", err)
	}
	var decoded struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.Unmarshal(rawJSON, &decoded); err != nil {
		t.Fatalf("unmarshal TranscriptPageOutput: %v", err)
	}
	if _, hasRaw := decoded.Entries[0]["raw_text"]; !hasRaw {
		t.Fatalf("expected raw_text in JSON for corrected entry[0]: %s", string(rawJSON))
	}
	if _, hasRaw := decoded.Entries[1]["raw_text"]; hasRaw {
		t.Fatalf("expected raw_text omitted in JSON for uncorrected entry[1]: %s", string(rawJSON))
	}
	if _, hasRaw := decoded.Entries[2]["raw_text"]; hasRaw {
		t.Fatalf("expected raw_text omitted in JSON for identical entry[2]: %s", string(rawJSON))
	}
}

func TestLiveEndToEnd40SegmentsCorrectionSearchAndTranscript(t *testing.T) {
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)

	typos := map[int]struct {
		wrong string
		right string
	}{
		3:  {wrong: "飞数妙计", right: "飞书妙记"},
		11: {wrong: "太瑞", right: "Tauri"},
		19: {wrong: "思快莱特", right: "SQLite"},
		27: {wrong: "威斯帕", right: "Whisper"},
		35: {wrong: "迪普格拉姆", right: "Deepgram"},
	}

	type asrSegJSON struct {
		Start      float64 `json:"start"`
		End        float64 `json:"end"`
		Speaker    string  `json:"speaker"`
		Text       string  `json:"text"`
		Confidence float64 `json:"confidence"`
	}
	asrSegs := make([]asrSegJSON, 40)
	expectedRaw := make([]string, 40)
	expectedEdits := make([]provider.CorrectionEdit, 0, len(typos))
	for i := range 40 {
		var text string
		if pair, ok := typos[i]; ok {
			text = fmt.Sprintf("第%02d段讨论：%s在本季度语音记忆项目中的接入细节。", i, pair.wrong)
			expectedEdits = append(expectedEdits, provider.CorrectionEdit{
				Seq:  i,
				From: pair.wrong,
				To:   pair.right,
			})
		} else {
			text = fmt.Sprintf("第%02d段讨论：确认单文件存储与极简部署策略保持不变。", i)
		}
		expectedRaw[i] = text
		asrSegs[i] = asrSegJSON{
			Start:      float64(i * 5),
			End:        float64(i*5 + 4),
			Speaker:    fmt.Sprintf("SPEAKER_%02d", i%2),
			Text:       text,
			Confidence: 0.95,
		}
	}

	asrRespBytes, _ := json.Marshal(map[string]any{"segments": asrSegs})
	patchContentBytes, _ := json.Marshal(provider.CorrectTranscriptResult{Edits: expectedEdits})
	correctRespBytes, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": string(patchContentBytes)}},
		},
	})
	sumRespBytes, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": `{"summary":"确认飞书妙记、Tauri、SQLite、Whisper 与 Deepgram 接入细节。","key_conclusions":["保留原始逐字稿不可变"],"tags":["技术评审"],"speaker_hints":[]}`}},
		},
	})

	mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write(asrRespBytes)
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "待校正窗口") {
				_, _ = w.Write(correctRespBytes)
				return
			}
			_, _ = w.Write(sumRespBytes)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer mockCloud.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	audioBytes := makeMinimalTestWAV(1, 16000, 100, 0x72)
	sum := sha256.Sum256(audioBytes)
	ing, err := ingestSvc.IngestStream(ctx, ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    "manual_import",
		SourceApp:     "feishu",
		ChannelLayout: "mono_mixed",
		Codec:         "wav",
		StartedAt:     "2026-12-12T10:00:00Z",
		DurationMs:    new(int64(200000)),
		SHA256:        hex.EncodeToString(sum[:]),
	}, "live-40seg.wav", bytes.NewReader(audioBytes))
	if err != nil {
		t.Fatalf("IngestStream: %v", err)
	}

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "whisper-1", Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}
	llm, err := provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	if _, _, err := store.AddHotwords(ctx, []string{"飞书妙记", "Tauri", "SQLite", "Whisper", "Deepgram"}, time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatalf("AddHotwords: %v", err)
	}

	worker, err := pipeline.NewWorker(pipeline.WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		ASR:       asr,
		LLM:       llm,
		Corrector: llm,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if !processed || err != nil {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}

	// 1. Verify search matches all 5 corrected terms and rejects the 5 replaced typos.
	for _, pair := range typos {
		hits, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: pair.right, Limit: 10})
		if err != nil {
			t.Fatalf("SearchMemories(%q): %v", pair.right, err)
		}
		if hits.Total != 1 || !strings.Contains(hits.Results[0].Snippet, pair.right) {
			t.Fatalf("SearchMemories(%q) = %+v, want 1 hit containing %q", pair.right, hits, pair.right)
		}
		stale, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: pair.wrong, Limit: 10})
		if err != nil {
			t.Fatalf("SearchMemories(%q): %v", pair.wrong, err)
		}
		if stale.Total != 0 {
			t.Fatalf("SearchMemories(stale %q) = %+v, want 0 hits", pair.wrong, stale)
		}
	}

	// 2. Collect all transcript pages and verify corrected text + preserved raw_text.
	var allEntries []TranscriptEntry
	for pageNum := 1; ; pageNum++ {
		p, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
			SessionID: ing.SessionID,
			Page:      new(pageNum),
			PageSize:  MaxTranscriptPageRunes,
		})
		if err != nil {
			t.Fatalf("GetTranscriptPage(page=%d): %v", pageNum, err)
		}
		allEntries = append(allEntries, p.Entries...)
		if !p.HasMore {
			break
		}
	}
	if len(allEntries) != 40 {
		t.Fatalf("total transcript entries = %d, want 40", len(allEntries))
	}
	for i, entry := range allEntries {
		if pair, ok := typos[i]; ok {
			wantCorrected := strings.Replace(expectedRaw[i], pair.wrong, pair.right, 1)
			if entry.Text != wantCorrected || entry.RawText != expectedRaw[i] {
				t.Fatalf("entry[%d] = {Text:%q, RawText:%q}, want {Text:%q, RawText:%q}",
					i, entry.Text, entry.RawText, wantCorrected, expectedRaw[i])
			}
		} else {
			if entry.Text != expectedRaw[i] || entry.RawText != "" {
				t.Fatalf("uncorrected entry[%d] = {Text:%q, RawText:%q}, want {Text:%q, RawText:\"\"}",
					i, entry.Text, entry.RawText, expectedRaw[i])
			}
		}
	}

	// 3. Verify SQLite transcript_segments.text is byte-identical to ASR output.
	rows, err := store.Reader().QueryContext(ctx, `
		SELECT seq, text FROM transcript_segments WHERE session_id = ? ORDER BY seq ASC
	`, ing.SessionID)
	if err != nil {
		t.Fatalf("query transcript_segments.text: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var (
			seq     int
			rawText string
		)
		if err := rows.Scan(&seq, &rawText); err != nil {
			t.Fatalf("scan raw text: %v", err)
		}
		if seq != count || rawText != expectedRaw[seq] {
			t.Fatalf("SQLite transcript_segments.text[seq=%d] = %q, want byte-identical %q", seq, rawText, expectedRaw[seq])
		}
		count++
	}
	if count != 40 {
		t.Fatalf("SQLite segment count = %d, want 40", count)
	}
}

func TestGetTranscriptPageAlignedRawTextForOversizedSegment(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	// Case A: 10,000-rune segment with only the last 4 runes corrected.
	prefix := strings.Repeat("这是一段用于长文本对齐分页验证的标准中文会议记录内容。", 384) // 384 * 26 = 9984 runes
	rawLong := prefix + "末尾记录飞数妙计功能验证完成。"                                   // 9984 + 15 = 9999 runes
	corrLong := prefix + "末尾记录飞书妙记功能验证完成。"

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-long', '长段对齐测试', 'desktop_macos', 'feishu', '2026-12-12T09:00:00Z', '2026-12-12T10:00:00Z', 3600000, 'done', '2026-12-12T10:00:00Z', '2026-12-12T10:00:00Z')
	`); err != nil {
		t.Fatalf("insert s-long: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
		VALUES ('s-long', 0, '[我]', 'left', 0, 3600000, ?, ?, 0.95, '2026-12-12T09:01:00Z')
	`, rawLong, corrLong); err != nil {
		t.Fatalf("insert long segment: %v", err)
	}

	page1, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
		SessionID: "s-long",
		Page:      new(1),
		PageSize:  200,
	})
	if err != nil {
		t.Fatalf("GetTranscriptPage(1): %v", err)
	}
	if len(page1.Entries) != 1 || page1.Entries[0].RawText != "" {
		t.Fatalf("unmodified page 1 must omit raw_text, got len=%d rawRunes=%d", len(page1.Entries), utf8.RuneCountInString(page1.Entries[0].RawText))
	}

	lastPage, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
		SessionID: "s-long",
		Page:      new(page1.TotalPages),
		PageSize:  200,
	})
	if err != nil {
		t.Fatalf("GetTranscriptPage(last): %v", err)
	}
	if len(lastPage.Entries) != 1 {
		t.Fatalf("last page entries = %d, want 1", len(lastPage.Entries))
	}
	lastEntry := lastPage.Entries[0]
	if !strings.Contains(lastEntry.Text, "飞书妙记") || !strings.Contains(lastEntry.RawText, "飞数妙计") {
		t.Fatalf("last page missing aligned diff: text=%q raw=%q", lastEntry.Text, lastEntry.RawText)
	}
	if rawRunes := utf8.RuneCountInString(lastEntry.RawText); rawRunes > 220 {
		t.Fatalf("last page raw_text too large: %d runes (want bounded near pageSize=200)", rawRunes)
	}

	// Case B: Length-changing edits ("太瑞" -> "Tauri", "威斯帕" -> "Whisper") in different pages.
	partA := strings.Repeat("甲组讨论前端框架。", 25) // 225 runes
	partB := strings.Repeat("乙组讨论数据库。", 50)  // 400 runes
	partC := strings.Repeat("丙组讨论语音转写。", 25) // 225 runes
	rawVar := "开头提到太瑞客户端。" + partA + partB + partC + "最后接入威斯帕模型。"
	corrVar := "开头提到Tauri客户端。" + partA + partB + partC + "最后接入Whisper模型。"

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-var', '变长对齐测试', 'desktop_macos', 'feishu', '2026-12-12T10:00:00Z', '2026-12-12T10:20:00Z', 1200000, 'done', '2026-12-12T10:20:00Z', '2026-12-12T10:20:00Z')
	`); err != nil {
		t.Fatalf("insert s-var: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
		VALUES ('s-var', 0, '[我]', 'left', 0, 1200000, ?, ?, 0.95, '2026-12-12T10:01:00Z')
	`, rawVar, corrVar); err != nil {
		t.Fatalf("insert var segment: %v", err)
	}

	var sawTauriDiff, sawWhisperDiff bool
	unmodifiedMiddlePages := 0
	for p := 1; ; p++ {
		pg, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{
			SessionID: "s-var",
			Page:      new(p),
			PageSize:  200,
		})
		if err != nil {
			t.Fatalf("GetTranscriptPage(s-var, %d): %v", p, err)
		}
		for _, e := range pg.Entries {
			if strings.Contains(e.Text, "Tauri") {
				if !strings.Contains(e.RawText, "太瑞") || utf8.RuneCountInString(e.RawText) > 220 {
					t.Fatalf("Tauri page bad raw_text: %q", e.RawText)
				}
				sawTauriDiff = true
			} else if strings.Contains(e.Text, "Whisper") {
				if !strings.Contains(e.RawText, "威斯帕") || utf8.RuneCountInString(e.RawText) > 220 {
					t.Fatalf("Whisper page bad raw_text: %q", e.RawText)
				}
				sawWhisperDiff = true
			} else if e.RawText == "" {
				unmodifiedMiddlePages++
			} else {
				t.Fatalf("unmodified page %d unexpectedly emitted raw_text: %q", p, e.RawText)
			}
		}
		if !pg.HasMore {
			break
		}
	}
	if !sawTauriDiff || !sawWhisperDiff || unmodifiedMiddlePages == 0 {
		t.Fatalf("aligned pagination summary unexpected: tauri=%v whisper=%v unmodified=%d", sawTauriDiff, sawWhisperDiff, unmodifiedMiddlePages)
	}
}

func TestListSpeakersDirectoryAndPipelineStatus(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	const ts = "2026-12-12T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('sp-s1', 'S1', 'desktop_macos', ?, ?, 60000, 'done', ?, ?),
			('sp-s2', 'S2', 'desktop_macos', ?, ?, 60000, 'processing', ?, ?);
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES
			('sp-a1', 'sp-s1', 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 60000, 'sha-sp-1', 100, 'archive/sp1.ogg', '{}', ?),
			('sp-a2', 'sp-s2', 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 60000, 'sha-sp-2', 100, 'archive/sp2.ogg', '{}', ?);
		INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
		VALUES
			('spk-self', '我', 1, '本人', ?, ?),
			('spk-alice', 'Alice Chen', 0, '产品经理', ?, ?),
			('spk-bob', 'Bob Wang', 0, '架构负责人', ?, ?);
		INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES
			('sp-s1', '[我]', 'spk-self', '我', 30000, 3, 0.5, ?),
			('sp-s1', 'spk_1', 'spk-alice', 'Alice Chen', 30000, 3, 0.5, ?);
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, last_error, created_at, updated_at)
		VALUES
			('j-queued', 'sp-s2', 'sp-a2', 'process', 'queued', 'queued', 0, 3, '', ?, ?),
			('j-proc', 'sp-s2', 'sp-a2', 'process', 'processing', 'transcribing', 1, 3, '', ?, ?),
			('j-fail-sql', 'sp-s1', 'sp-a1', 'process', 'failed', 'summarizing', 3, 3, 'SQL logic error: no such table: foo in /var/lib/heard/heard.db', ?, ?),
			('j-fail-path', 'sp-s1', 'sp-a1', 'voiceprint', 'failed', 'extracting', 3, 3, 'open /tmp/heard-secret/audio.ogg: permission denied', ?, ?),
			('j-done', 'sp-s1', 'sp-a1', 'process', 'done', 'done', 1, 3, '', ?, ?);
	`, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed speakers and jobs: %v", err)
	}

	dirAll, err := svc.ListSpeakersDirectory(ctx, ListSpeakersInput{})
	if err != nil {
		t.Fatalf("ListSpeakersDirectory all: %v", err)
	}
	if dirAll.Total != 3 || len(dirAll.Speakers) != 3 || dirAll.HasMore {
		t.Fatalf("unexpected directory all: %+v", dirAll)
	}
	if !dirAll.Speakers[0].IsSelf || dirAll.Speakers[0].SpeakerID != "spk-self" {
		t.Fatalf("expected self speaker first, got %+v", dirAll.Speakers[0])
	}

	dirPaged, err := svc.ListSpeakersDirectory(ctx, ListSpeakersInput{Limit: 2, Offset: 0})
	if err != nil || len(dirPaged.Speakers) != 2 || !dirPaged.HasMore || dirPaged.Total != 3 {
		t.Fatalf("unexpected directory page 1: (%+v, %v)", dirPaged, err)
	}
	dirFiltered, err := svc.ListSpeakersDirectory(ctx, ListSpeakersInput{Query: "产品"})
	if err != nil || dirFiltered.Total != 1 || dirFiltered.Speakers[0].SpeakerID != "spk-alice" {
		t.Fatalf("unexpected filtered speakers: (%+v, %v)", dirFiltered, err)
	}
	if _, err := svc.ListSpeakersDirectory(ctx, ListSpeakersInput{Offset: -1}); err == nil {
		t.Fatal("expected validation error for negative offset")
	}

	rtOnline := false
	svcWithRT, err := New(store, nil, WithRuntimeStatus(func() PipelineRuntimeStatus {
		return PipelineRuntimeStatus{
			ASRConfigured:    true,
			ASRBackend:       "local_infer",
			LocalInferActive: true,
			LocalInferOnline: rtOnline,
			LLMConfigured:    true,
		}
	}))
	if err != nil {
		t.Fatalf("service.New with runtime status: %v", err)
	}

	st, err := svcWithRT.GetPipelineStatus(ctx, GetPipelineStatusInput{RecentLimit: 5})
	if err != nil {
		t.Fatalf("GetPipelineStatus: %v", err)
	}
	if st.Healthy {
		t.Fatalf("expected healthy=false when failed jobs > 0 and local_infer offline: %+v", st)
	}
	if st.Jobs.Queued != 1 || st.Jobs.Processing != 1 || st.Jobs.Failed != 2 || st.Jobs.Done != 1 {
		t.Fatalf("unexpected job counts: %+v", st.Jobs)
	}
	if len(st.ActiveJobs) != 1 || st.ActiveJobs[0].Stage != "transcribing" {
		t.Fatalf("unexpected active jobs: %+v", st.ActiveJobs)
	}
	if len(st.RecentFailed) != 2 {
		t.Fatalf("unexpected recent failed jobs: %+v", st.RecentFailed)
	}
	for _, fj := range st.RecentFailed {
		lower := strings.ToLower(fj.ErrorSummary)
		if strings.Contains(lower, "sqlite") || strings.Contains(lower, "no such table") || strings.Contains(fj.ErrorSummary, "/var/lib/heard") || strings.Contains(fj.ErrorSummary, "/tmp/heard-secret") {
			t.Fatalf("failed job error summary leaked internal details: %q", fj.ErrorSummary)
		}
	}
	if st.Runtime == nil || !st.Runtime.LocalInferActive || st.Runtime.LocalInferOnline {
		t.Fatalf("unexpected runtime status: %+v", st.Runtime)
	}
}

func TestVoiceStatsTimezoneCalendarBoundariesAndDoneStatusFilter(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	// Fix "now" to 2026-12-19T17:00:00Z == 2026-12-20T01:00:00+08:00 (Sunday in Asia/Shanghai, Saturday in UTC).
	svc.now = func() time.Time {
		return time.Date(2026, 12, 19, 17, 0, 0, 0, time.UTC)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			-- 2026-12-19 23:30..23:50 +08:00 (Dec 19 in Shanghai, Dec 19 in UTC)
			('tz-prev-day', '上海前一天深夜', 'meeting', 'desktop_macos', 'feishu', '2026-12-19T15:30:00Z', '2026-12-19T15:50:00Z', 1200000, 'done', '2026-12-19T15:50:00Z', '2026-12-19T15:50:00Z'),
			-- 2026-12-20 00:15..00:45 +08:00 (Dec 20 in Shanghai, Dec 19 in UTC)
			('tz-today-sh', '上海当天凌晨', 'meeting', 'desktop_macos', 'feishu', '2026-12-19T16:15:00Z', '2026-12-19T16:45:00Z', 1800000, 'done', '2026-12-19T16:45:00Z', '2026-12-19T16:45:00Z'),
			-- Queued & failed sessions on the same Shanghai day must be excluded from stats!
			('tz-queued', '排队中会话', 'meeting', 'desktop_macos', 'feishu', '2026-12-19T16:20:00Z', '2026-12-19T16:50:00Z', 1800000, 'queued', '2026-12-19T16:50:00Z', '2026-12-19T16:50:00Z'),
			('tz-failed', '失败会话', 'meeting', 'desktop_macos', 'feishu', '2026-12-19T16:25:00Z', '2026-12-19T16:55:00Z', 1800000, 'failed', '2026-12-19T16:55:00Z', '2026-12-19T16:55:00Z'),
			-- Previous ISO week (2026-12-13 23:00 +08:00 = Sunday of previous week)
			('tz-prev-week', '上周日深夜', 'meeting', 'desktop_macos', 'feishu', '2026-12-13T15:00:00Z', '2026-12-13T15:30:00Z', 1800000, 'done', '2026-12-13T15:30:00Z', '2026-12-13T15:30:00Z'),
			-- Previous month (2026-11-30 23:30 +08:00)
			('tz-prev-month', '上月末深夜', 'meeting', 'desktop_macos', 'feishu', '2026-11-30T15:30:00Z', '2026-11-30T15:50:00Z', 1200000, 'done', '2026-11-30T15:50:00Z', '2026-11-30T15:50:00Z')
	`); err != nil {
		t.Fatalf("seed tz sessions: %v", err)
	}

	// Asia/Shanghai calendar day 2026-12-20: only tz-today-sh (excludes tz-prev-day, tz-queued, tz-failed).
	shDay, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "day", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats Shanghai day: %v", err)
	}
	if shDay.From != "2026-12-20T00:00:00+08:00" || shDay.To != "2026-12-21T00:00:00+08:00" {
		t.Fatalf("unexpected Shanghai day bounds: from=%s to=%s", shDay.From, shDay.To)
	}
	if shDay.SessionCount != 1 || shDay.TotalDurationMs != 1800000 {
		t.Fatalf("Shanghai day stats = (count=%d dur=%d), want (1, 1800000)", shDay.SessionCount, shDay.TotalDurationMs)
	}

	// UTC calendar day 2026-12-19: includes BOTH tz-prev-day and tz-today-sh, still excludes queued/failed.
	utcDay, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "day", Timezone: "UTC"})
	if err != nil {
		t.Fatalf("GetVoiceStats UTC day: %v", err)
	}
	if utcDay.From != "2026-12-19T00:00:00Z" || utcDay.To != "2026-12-20T00:00:00Z" {
		t.Fatalf("unexpected UTC day bounds: from=%s to=%s", utcDay.From, utcDay.To)
	}
	if utcDay.SessionCount != 2 || utcDay.TotalDurationMs != 3000000 {
		t.Fatalf("UTC day stats = (count=%d dur=%d), want (2, 3000000)", utcDay.SessionCount, utcDay.TotalDurationMs)
	}

	// Asia/Shanghai calendar week (Mon 2026-12-14 .. Mon 2026-12-21): includes tz-prev-day + tz-today-sh, excludes tz-prev-week.
	shWeek, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "week", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats Shanghai week: %v", err)
	}
	if shWeek.From != "2026-12-14T00:00:00+08:00" || shWeek.To != "2026-12-21T00:00:00+08:00" {
		t.Fatalf("unexpected Shanghai week bounds: from=%s to=%s", shWeek.From, shWeek.To)
	}
	if shWeek.SessionCount != 2 {
		t.Fatalf("Shanghai week count = %d, want 2", shWeek.SessionCount)
	}

	// Asia/Shanghai calendar month (2026-12-01 .. 2027-01-01): includes Dec 13, Dec 19, Dec 20 (3 done), excludes Nov 30.
	shMonth, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "month", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats Shanghai month: %v", err)
	}
	if shMonth.From != "2026-12-01T00:00:00+08:00" || shMonth.To != "2027-01-01T00:00:00+08:00" {
		t.Fatalf("unexpected Shanghai month bounds: from=%s to=%s", shMonth.From, shMonth.To)
	}
	if shMonth.SessionCount != 3 {
		t.Fatalf("Shanghai month count = %d, want 3", shMonth.SessionCount)
	}

	// Invalid IANA timezone returns ValidationError.
	if _, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "day", Timezone: "Mars/Olympus_Mons"}); err == nil {
		t.Fatal("expected error for invalid IANA timezone")
	} else if _, ok := errors.AsType[*ValidationError](err); !ok {
		t.Fatalf("expected ValidationError for invalid timezone, got %T: %v", err, err)
	}
}

func TestProposeAndApproveUpdateKindAndUpdateTags(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, tags_json, created_at, updated_at)
		VALUES ('s-kt', '误判噪声会议', 'media_or_noise', 'offline_bean', '2026-12-12T09:00:00Z', '2026-12-12T09:30:00Z', 1800000, 'done', '["旧标签"]', '2026-12-12T09:30:00Z', '2026-12-12T09:30:00Z')
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	// Invalid kind rejected.
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_kind",
		Payload:   map[string]any{"kind": "podcast"},
		Reason:    "invalid",
	}); err == nil {
		t.Fatal("expected invalid kind error")
	}
	// Unknown field in update_kind rejected.
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_kind",
		Payload:   map[string]any{"kind": "meeting", "extra": true},
		Reason:    "extra field",
	}); err == nil {
		t.Fatal("expected unknown field error in update_kind")
	}

	// Rescue media_or_noise -> meeting.
	kindDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_kind",
		Payload:   map[string]any{"kind": " Meeting "},
		Reason:    "这是线下产品评审，不是播客",
	})
	if err != nil {
		t.Fatalf("ProposeEdit update_kind: %v", err)
	}
	if !strings.Contains(kindDraft.DiffPreview, "media_or_noise -> meeting") {
		t.Fatalf("unexpected kind diff preview: %q", kindDraft.DiffPreview)
	}
	// Duplicate pending kind draft rejected.
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_kind",
		Payload:   map[string]any{"kind": "meeting"},
		Reason:    "dup",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate kind draft, got %v", err)
	}

	if _, err := svc.ApproveDraft(ctx, kindDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft update_kind: %v", err)
	}
	ov, err := svc.GetSessionOverview(ctx, "s-kt")
	if err != nil || ov.Kind != db.SessionKindMeeting {
		t.Fatalf("overview after update_kind = (%+v, %v), want kind=meeting", ov, err)
	}

	// Invalid tags rejected (blank element, non-array).
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_tags",
		Payload:   map[string]any{"tags": []string{"  "}},
		Reason:    "blank tag",
	}); err == nil {
		t.Fatal("expected error for blank tag element")
	}

	// Valid tags draft trims & deduplicates.
	tagsDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_tags",
		Payload:   map[string]any{"tags": []string{" 报价 ", "产品评审", "报价"}},
		Reason:    "补齐主题标签",
	})
	if err != nil {
		t.Fatalf("ProposeEdit update_tags: %v", err)
	}
	// Duplicate normalized tags draft rejected.
	if _, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_tags",
		Payload:   map[string]any{"tags": []string{"报价", "产品评审"}},
		Reason:    "dup tags",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate tags draft, got %v", err)
	}
	if _, err := svc.ApproveDraft(ctx, tagsDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft update_tags: %v", err)
	}
	ov2, err := svc.GetSessionOverview(ctx, "s-kt")
	if err != nil || len(ov2.Tags) != 2 || ov2.Tags[0] != "报价" || ov2.Tags[1] != "产品评审" {
		t.Fatalf("overview after update_tags = (%+v, %v)", ov2, err)
	}

	// Empty array clears tags cleanly.
	clearDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-kt",
		EditType:  "update_tags",
		Payload:   map[string]any{"tags": []string{}},
		Reason:    "清空标签",
	})
	if err != nil {
		t.Fatalf("ProposeEdit clear tags: %v", err)
	}
	if _, err := svc.ApproveDraft(ctx, clearDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft clear tags: %v", err)
	}
	ov3, err := svc.GetSessionOverview(ctx, "s-kt")
	if err != nil || len(ov3.Tags) != 0 {
		t.Fatalf("overview after clearing tags = (%+v, %v)", ov3, err)
	}
}

func TestSanitizePipelineErrorSummaryHardening(t *testing.T) {
	dbCases := []string{
		"database disk image is malformed: fts5: missing row 42 from content table sessions (11)",
		"disk I/O error (10)",
		"database or disk is full (13)",
		"unable to open database file (14)",
		"attempt to write a readonly database (8)",
		"sql: database is closed",
		"FOREIGN KEY constraint failed (787)",
	}
	for _, raw := range dbCases {
		if got := sanitizePipelineErrorSummary(raw); got != "internal database error" {
			t.Errorf("sanitizePipelineErrorSummary(%q) = %q, want %q", raw, got, "internal database error")
		}
	}

	redactCases := []struct {
		name      string
		raw       string
		forbidden []string
		wantSub   string
	}{
		{
			name:      "file_uri_and_flags",
			raw:       `failed loading file:/var/lib/heard/heard.db with --model=/opt/heard/models/wespeaker.onnx path=/Users/alice/heard/audio.ogg`,
			forbidden: []string{"/var/lib/heard", "/opt/heard", "/Users/alice", "wespeaker.onnx"},
			wantSub:   "<path>",
		},
		{
			name:      "paths_with_spaces_unix_and_windows",
			raw:       `open /Users/alice/Library/Application Support/heard/archive/a.ogg failed; exec C:\Program Files\heard\ffmpeg.exe and output="/tmp/my clip.ogg"`,
			forbidden: []string{"Application Support", "alice", "a.ogg", "Program Files", "ffmpeg.exe", "my clip.ogg"},
			wantSub:   "<path>",
		},
		{
			name:      "internal_url_and_credentials",
			raw:       `POST http://100.64.1.2:8090/v1/audio/transcriptions?token=secret123 failed: Authorization: Bearer sk-proj-1234567890abcdef jwt=eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U api_key=sk-abcdef12345678`,
			forbidden: []string{"100.64.1.2", "secret123", "sk-proj-1234567890abcdef", "eyJhbGci", "sk-abcdef12345678"},
			wantSub:   "<url>",
		},
	}
	for _, tc := range redactCases {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizePipelineErrorSummary(tc.raw)
			for _, bad := range tc.forbidden {
				if strings.Contains(got, bad) {
					t.Errorf("sanitizePipelineErrorSummary leaked %q in %q", bad, got)
				}
			}
			if tc.wantSub != "" && !strings.Contains(got, tc.wantSub) {
				t.Errorf("sanitizePipelineErrorSummary(%q) = %q, expected %q", tc.raw, got, tc.wantSub)
			}
		})
	}

	benign := "upstream ASR returned 503 (attempt 1/3)"
	if got := sanitizePipelineErrorSummary(benign); got != benign {
		t.Errorf("benign error mutated: got %q, want %q", got, benign)
	}
}

func TestVoiceStatsCalendarEdgeCases(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES
			('edge-dec20', '12月20日会议', 'meeting', 'desktop_macos', 'feishu', '2026-12-20T02:00:00Z', '2026-12-20T02:30:00Z', 1800000, 'done', '2026-12-20T02:30:00Z', '2026-12-20T02:30:00Z'),
			('edge-dec21', '12月21日零点会议', 'meeting', 'desktop_macos', 'feishu', '2026-12-20T16:00:00Z', '2026-12-20T16:30:00Z', 1800000, 'done', '2026-12-20T16:30:00Z', '2026-12-20T16:30:00Z')
	`); err != nil {
		t.Fatalf("seed edge sessions: %v", err)
	}

	// 1. Month-end clamping on hasFrom && !hasTo: Jan 31 + 1 month -> Feb 28 (non-leap) / Feb 29 (leap).
	janNonLeap, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "month",
		Timezone: "Asia/Shanghai",
		From:     "2026-01-31T00:00:00+08:00",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats Jan 31 non-leap: %v", err)
	}
	if janNonLeap.To != "2026-02-28T00:00:00+08:00" {
		t.Fatalf("Jan 31 2026 + 1 month To = %s, want 2026-02-28T00:00:00+08:00", janNonLeap.To)
	}

	janLeap, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "month",
		Timezone: "UTC",
		From:     "2024-01-31T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats Jan 31 leap: %v", err)
	}
	if janLeap.To != "2024-02-29T00:00:00Z" {
		t.Fatalf("Jan 31 2024 + 1 month To = %s, want 2024-02-29T00:00:00Z", janLeap.To)
	}

	// 2. DST midnight spring-forward (America/Havana clocks jump 00:00 -> 01:00 on 2026-03-08).
	havanaDay, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "day",
		Timezone: "America/Havana",
		From:     "2026-03-07T00:00:00-05:00",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats Havana DST: %v", err)
	}
	if havanaDay.To != "2026-03-08T01:00:00-04:00" {
		t.Fatalf("Havana DST day To = %s, want 2026-03-08T01:00:00-04:00", havanaDay.To)
	}

	// 3. !hasFrom && hasTo with exact local midnight resolves the preceding calendar period as half-open [from, to).
	toMidnightDay, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "day",
		Timezone: "Asia/Shanghai",
		To:       "2026-12-21T00:00:00+08:00",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats midnight day To: %v", err)
	}
	if toMidnightDay.From != "2026-12-20T00:00:00+08:00" || toMidnightDay.To != "2026-12-21T00:00:00+08:00" {
		t.Fatalf("midnight day To bounds = [%s, %s), want [2026-12-20T00:00:00+08:00, 2026-12-21T00:00:00+08:00)", toMidnightDay.From, toMidnightDay.To)
	}
	// edge-dec20 (Dec 20 10:00 +08) included; edge-dec21 (Dec 21 00:00 +08) excluded by half-open bound.
	if toMidnightDay.SessionCount != 1 || toMidnightDay.TotalDurationMs != 1800000 {
		t.Fatalf("midnight day To stats = (count=%d dur=%d), want (1, 1800000)", toMidnightDay.SessionCount, toMidnightDay.TotalDurationMs)
	}

	toMidnightWeek, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "week",
		Timezone: "Asia/Shanghai",
		To:       "2026-12-21T00:00:00+08:00", // Monday 00:00
	})
	if err != nil {
		t.Fatalf("GetVoiceStats midnight week To: %v", err)
	}
	if toMidnightWeek.From != "2026-12-14T00:00:00+08:00" || toMidnightWeek.To != "2026-12-21T00:00:00+08:00" || toMidnightWeek.SessionCount != 1 {
		t.Fatalf("midnight week To = %+v", toMidnightWeek)
	}

	toMidnightMonth, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "month",
		Timezone: "Asia/Shanghai",
		To:       "2027-01-01T00:00:00+08:00",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats midnight month To: %v", err)
	}
	if toMidnightMonth.From != "2026-12-01T00:00:00+08:00" || toMidnightMonth.To != "2027-01-01T00:00:00+08:00" || toMidnightMonth.SessionCount != 2 {
		t.Fatalf("midnight month To = %+v", toMidnightMonth)
	}
}

func TestVoiceStatsRollingPeriodsCrossYearBoundary(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	// Simulate 2027-01-01 19:08:00 +08:00 (2027-01-01T11:08:00Z): cross-month & cross-year day 1.
	shLoc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation Asia/Shanghai: %v", err)
	}
	fixedNow := time.Date(2027, 1, 1, 19, 8, 0, 0, shLoc)
	svc.now = func() time.Time { return fixedNow }

	// Seed sessions across Dec 2026 and Jan 1, 2027:
	// - r-dec02:   2026-12-02 22:00..22:30 +08 (outside 30d: starts 2026-12-03 00:00 +08)
	// - r-dec03:   2026-12-03 09:00..09:30 +08 (inside 30d, outside 7d)
	// - r-dec25-end-midnight: 2026-12-25 23:00..2026-12-26 00:00 +08 (ended right at 7d start -> excluded from 7d, inside 30d)
	// - r-dec26:   2026-12-26 10:00..10:30 +08 (inside 7d & 30d, outside 24h)
	// - r-dec31-early: 2026-12-31 18:00..18:30 +08 (outside 24h, inside 7d & 30d)
	// - r-dec31-late:  2026-12-31 20:00..20:30 +08 (inside 24h, 7d, 30d)
	// - r-jan01:   2027-01-01 10:00..10:30 +08 (inside 24h, 7d, 30d)
	// - r-future:  2027-01-02 10:00..10:30 +08 (future -> must never be included in rolling windows)
	seed := []struct {
		id, start, end string
	}{
		{"r-dec02", "2026-12-02T14:00:00Z", "2026-12-02T14:30:00Z"},
		{"r-dec03", "2026-12-03T01:00:00Z", "2026-12-03T01:30:00Z"},
		{"r-dec25-end-midnight", "2026-12-25T15:00:00Z", "2026-12-25T16:00:00Z"},
		{"r-dec26", "2026-12-26T02:00:00Z", "2026-12-26T02:30:00Z"},
		{"r-dec31-early", "2026-12-31T10:00:00Z", "2026-12-31T10:30:00Z"},
		{"r-dec31-late", "2026-12-31T12:00:00Z", "2026-12-31T12:30:00Z"},
		{"r-jan01", "2027-01-01T02:00:00Z", "2027-01-01T02:30:00Z"},
		{"r-future", "2027-01-02T02:00:00Z", "2027-01-02T02:30:00Z"},
	}
	for _, s := range seed {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, source_app, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'meeting', 'desktop_macos', 'feishu', ?, ?, 1800000, 'done', ?, ?)
		`, s.id, s.id, s.start, s.end, s.end, s.end); err != nil {
			t.Fatalf("seed %s: %v", s.id, err)
		}
	}

	// 1. 24h: [2026-12-31T19:08:00+08:00, 2027-01-01T19:08:00+08:00] -> r-dec31-late + r-jan01 (2 sessions).
	out24h, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "24h", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats 24h: %v", err)
	}
	if out24h.From != "2026-12-31T19:08:00+08:00" || out24h.To != "2027-01-01T19:08:00+08:00" {
		t.Fatalf("24h bounds = [%s, %s], want [2026-12-31T19:08:00+08:00, 2027-01-01T19:08:00+08:00]", out24h.From, out24h.To)
	}
	if out24h.SessionCount != 2 {
		t.Fatalf("24h SessionCount = %d, want 2", out24h.SessionCount)
	}

	// 2. 7d: (2026-12-26T00:00:00+08:00, 2027-01-01T19:08:00+08:00] -> r-dec26, r-dec31-early, r-dec31-late, r-jan01 (4 sessions).
	// Crucially: To is now (never future 2027-01-04), and r-dec25-end-midnight ending at Dec 26 00:00 is excluded.
	out7d, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "7d", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats 7d: %v", err)
	}
	if out7d.From != "2026-12-26T00:00:00+08:00" || out7d.To != "2027-01-01T19:08:00+08:00" {
		t.Fatalf("7d bounds = [%s, %s], want [2026-12-26T00:00:00+08:00, 2027-01-01T19:08:00+08:00]", out7d.From, out7d.To)
	}
	if out7d.SessionCount != 4 {
		t.Fatalf("7d SessionCount = %d, want 4", out7d.SessionCount)
	}

	// 3. 30d: (2026-12-03T00:00:00+08:00, 2027-01-01T19:08:00+08:00] -> includes Dec 3..Jan 1 (6 sessions), excludes Dec 2 & future.
	out30d, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "30d", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats 30d: %v", err)
	}
	if out30d.From != "2026-12-03T00:00:00+08:00" || out30d.To != "2027-01-01T19:08:00+08:00" {
		t.Fatalf("30d bounds = [%s, %s], want [2026-12-03T00:00:00+08:00, 2027-01-01T19:08:00+08:00]", out30d.From, out30d.To)
	}
	if out30d.SessionCount != 6 {
		t.Fatalf("30d SessionCount = %d, want 6", out30d.SessionCount)
	}

	// 4. Backward compatibility: calendar "month" on 2027-01-01 still uses [2027-01-01, 2027-02-01).
	calMonth, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "month", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats calendar month: %v", err)
	}
	if calMonth.From != "2027-01-01T00:00:00+08:00" || calMonth.To != "2027-02-01T00:00:00+08:00" {
		t.Fatalf("calendar month bounds = [%s, %s)", calMonth.From, calMonth.To)
	}

	// 5. Timezone shifts the local-day boundary for 7d when UTC is still 2026-12-31 while Shanghai is 2027-01-01.
	svc.now = func() time.Time { return time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC) } // 2027-01-01 02:00 +08:00
	sh7d, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "7d", Timezone: "Asia/Shanghai"})
	if err != nil {
		t.Fatalf("GetVoiceStats sh7d: %v", err)
	}
	if sh7d.From != "2026-12-26T00:00:00+08:00" || sh7d.To != "2027-01-01T02:00:00+08:00" {
		t.Fatalf("sh7d bounds = [%s, %s]", sh7d.From, sh7d.To)
	}
	utc7d, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{Period: "7d", Timezone: "UTC"})
	if err != nil {
		t.Fatalf("GetVoiceStats utc7d: %v", err)
	}
	if utc7d.From != "2026-12-25T00:00:00Z" || utc7d.To != "2026-12-31T18:00:00Z" {
		t.Fatalf("utc7d bounds = [%s, %s]", utc7d.From, utc7d.To)
	}
	// r-dec25-end-midnight (2026-12-25T15:00Z..16:00Z) is included in UTC 7d (starts Dec 25 00:00Z) but excluded in Shanghai 7d (starts Dec 26 00:00+08 = Dec 25 16:00Z).
	if utc7d.SessionCount != sh7d.SessionCount+1 {
		t.Fatalf("timezone boundary difference: utc7d=%d sh7d=%d, want utc7d == sh7d + 1", utc7d.SessionCount, sh7d.SessionCount)
	}

	// 6. Explicit midnight To for 7d resolves preceding 7 local days half-open [Dec 25 00:00, Jan 1 00:00).
	mid7d, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period:   "7d",
		Timezone: "Asia/Shanghai",
		To:       "2027-01-01T00:00:00+08:00",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats midnight To 7d: %v", err)
	}
	if mid7d.From != "2026-12-25T00:00:00+08:00" || mid7d.To != "2027-01-01T00:00:00+08:00" {
		t.Fatalf("midnight To 7d bounds = [%s, %s)", mid7d.From, mid7d.To)
	}
	if mid7d.SessionCount != 4 { // r-dec25-end-midnight, r-dec26, r-dec31-early, r-dec31-late
		t.Fatalf("midnight To 7d SessionCount = %d, want 4", mid7d.SessionCount)
	}
}

func TestGetPipelineStatusRecentFailedPreservesFailedStage(t *testing.T) {
	ctx := t.Context()
	svc, store, _ := setupServiceTest(t)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES ('fs-s', 'manual_import', '2026-12-20T10:00:00Z', '2026-12-20T10:01:00Z', 'failed', '2026-12-20T10:00:00Z', '2026-12-20T10:01:00Z');
		INSERT INTO audio_assets(id, session_id, role, source_type, channel_layout, started_at, ended_at, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('fs-a', 'fs-s', 'primary', 'manual_import', 'mono_mixed', '2026-12-20T10:00:00Z', '2026-12-20T10:01:00Z', 'fs-sha', 100, 'archive/a.ogg', '{}', '2026-12-20T10:00:00Z');
		INSERT INTO jobs(id, session_id, asset_id, job_type, status, stage, failed_stage, attempts, max_attempts, last_error, created_at, updated_at)
		VALUES ('fs-j', 'fs-s', 'fs-a', 'transcribe', 'failed', 'failed', 'embedding', 3, 3, 'HTTP 500', '2026-12-20T10:00:00Z', '2026-12-20T10:01:00Z');
	`); err != nil {
		t.Fatalf("seed failed job: %v", err)
	}

	out, err := svc.GetPipelineStatus(ctx, GetPipelineStatusInput{})
	if err != nil {
		t.Fatalf("GetPipelineStatus: %v", err)
	}
	if len(out.RecentFailed) != 1 {
		t.Fatalf("expected 1 failed job, got %+v", out.RecentFailed)
	}
	got := out.RecentFailed[0]
	if got.Stage != "embedding" || got.FailedStage != "embedding" {
		t.Fatalf("expected failed stage 'embedding', got Stage=%q FailedStage=%q", got.Stage, got.FailedStage)
	}
}
