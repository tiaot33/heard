package service

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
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

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	svc, err := New(store, ingestSvc, nil)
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
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, status, action_items_json, tags_json, created_at, updated_at)
		VALUES
			('vs1', '周会', 'desktop_macos', 'tencent_meeting', '2026-12-10T10:00:00Z', '2026-12-10T11:00:00Z', 3600000, 'done', '[{"task":"跟进报价"},{"task":"发纪要"}]', '["预算","周会"]', '2026-12-10T11:00:00Z', '2026-12-10T11:00:00Z'),
			('vs2', '同步', 'desktop_windows', 'feishu', '2026-12-11T10:00:00Z', '2026-12-11T10:30:00Z', 1800000, 'done', '[{"task":"评审接口"}]', '["预算","架构"]', '2026-12-11T10:30:00Z', '2026-12-11T10:30:00Z'),
			('vs-old', '上月', 'phone_memo', '', '2026-10-01T10:00:00Z', '2026-10-01T10:30:00Z', 1800000, 'done', '[{"task":"旧待办"}]', '["旧标签"]', '2026-10-01T10:30:00Z', '2026-10-01T10:30:00Z')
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
	if out.SessionCount != 2 || out.TotalDurationMs != 5400000 || out.ActionItemsTotal != 3 || out.TotalTurns != 40 {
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
	todosDraft, err := svc.ProposeEdit(ctx, ProposeEditInput{
		SessionID: "s-edit",
		EditType:  "update_todos",
		Payload: map[string]any{
			"action_items": []map[string]any{
				{"task": "发送正式报价单", "owner": "张三", "deadline": "周五"},
			},
		},
		Reason: "补充待办",
	})
	if err != nil {
		t.Fatalf("ProposeEdit update_todos: %v", err)
	}

	ovBefore, err := svc.GetSessionOverview(ctx, "s-edit")
	if err != nil {
		t.Fatalf("GetSessionOverview before review: %v", err)
	}
	if ovBefore.PendingDraftsCount != 4 {
		t.Fatalf("pending_drafts_count = %d, want 4", ovBefore.PendingDraftsCount)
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
	if _, err := svc.ApproveDraft(ctx, todosDraft.DraftID); err != nil {
		t.Fatalf("ApproveDraft todos: %v", err)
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
	if ovAfter.Title != "旧标题" || ovAfter.Summary != "更新后的清晰摘要" || len(ovAfter.KeyConclusions) != 1 || len(ovAfter.ActionItems) != 1 || ovAfter.PendingDraftsCount != 0 {
		t.Fatalf("unexpected session overview after draft review: %+v", ovAfter)
	}
}

func TestIngestAudioAndJobStatus(t *testing.T) {
	ctx := t.Context()
	svc, _, dataDir := setupServiceTest(t)

	audioPath := filepath.Join(dataDir, "sample.wav")
	audioBytes := []byte("RIFF-fake-wav-content-for-service-test")
	if err := os.WriteFile(audioPath, audioBytes, 0o600); err != nil {
		t.Fatalf("write sample wav: %v", err)
	}
	sum := sha256.Sum256(audioBytes)
	meta := map[string]any{
		"schema_version": "1.0",
		"source_type":    "manual_import",
		"channel_layout": "mono_mixed",
		"codec":          "wav",
		"started_at":     "2026-12-12T10:00:00Z",
		"duration_ms":    5000,
		"sha256":         hex.EncodeToString(sum[:]),
	}

	if _, err := svc.IngestAudio(ctx, IngestAudioInput{FilePath: dataDir, Meta: meta}); err == nil {
		t.Fatal("expected error when ingesting a directory")
	}

	res1, err := svc.IngestAudio(ctx, IngestAudioInput{FilePath: audioPath, Meta: meta})
	if err != nil {
		t.Fatalf("IngestAudio 1: %v", err)
	}
	if res1.Deduplicated || res1.JobID == "" || res1.SessionID == "" || res1.Status != "queued" {
		t.Fatalf("unexpected IngestAudio 1 result: %+v", res1)
	}

	res2, err := svc.IngestAudio(ctx, IngestAudioInput{FilePath: audioPath, Meta: meta})
	if err != nil {
		t.Fatalf("IngestAudio 2: %v", err)
	}
	if !res2.Deduplicated || res2.JobID != res1.JobID || res2.AssetID != res1.AssetID {
		t.Fatalf("expected deduplicated ingest result, got %+v", res2)
	}

	job, err := svc.GetJobStatus(ctx, res1.JobID)
	if err != nil {
		t.Fatalf("GetJobStatus: %v", err)
	}
	if job.JobID != res1.JobID || job.SessionID != res1.SessionID || job.Status != "queued" {
		t.Fatalf("unexpected GetJobStatus result: %+v", job)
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
