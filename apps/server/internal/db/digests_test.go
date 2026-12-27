package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestDigestsCRUDAndEligibleSessionsFilter(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// Upsert & Get daily and weekly digests.
	if _, err := store.UpsertDigest(ctx, DigestRecord{
		PeriodType:         "monthly",
		PeriodKey:          "2026-12",
		ContentJSON:        `{}`,
		GeneratedAt:        "2026-12-26T10:00:00Z",
		SourceMaxUpdatedAt: "2026-12-26T09:00:00Z",
	}); err == nil {
		t.Fatal("expected validation error for invalid period_type")
	}

	saved, err := store.UpsertDigest(ctx, DigestRecord{
		PeriodType:         DigestPeriodDaily,
		PeriodKey:          "2026-12-26",
		ContentJSON:        `{"overview":"初版"}`,
		SessionCount:       2,
		GeneratedAt:        "2026-12-26T10:00:00Z",
		SourceMaxUpdatedAt: "2026-12-26T09:30:00Z",
	})
	if err != nil {
		t.Fatalf("UpsertDigest: %v", err)
	}
	if saved.SessionCount != 2 {
		t.Fatalf("SessionCount = %d, want 2", saved.SessionCount)
	}

	got, ok, err := store.GetDigest(ctx, DigestPeriodDaily, "2026-12-26")
	if err != nil || !ok {
		t.Fatalf("GetDigest: ok=%v err=%v", ok, err)
	}
	if got.ContentJSON != `{"overview":"初版"}` {
		t.Fatalf("ContentJSON = %q, want initial", got.ContentJSON)
	}

	// Update via upsert.
	if _, err := store.UpsertDigest(ctx, DigestRecord{
		PeriodType:         DigestPeriodDaily,
		PeriodKey:          "2026-12-26",
		ContentJSON:        `{"overview":"更新版"}`,
		SessionCount:       3,
		GeneratedAt:        "2026-12-26T11:00:00Z",
		SourceMaxUpdatedAt: "2026-12-26T10:30:00Z",
	}); err != nil {
		t.Fatalf("UpsertDigest update: %v", err)
	}
	got, ok, err = store.GetDigest(ctx, DigestPeriodDaily, "2026-12-26")
	if err != nil || !ok || got.SessionCount != 3 || got.ContentJSON != `{"overview":"更新版"}` {
		t.Fatalf("GetDigest after upsert = %+v (ok=%v err=%v)", got, ok, err)
	}

	// Seed sessions to test ListDigestEligibleSessions filtering.
	insertSess := func(id, title, kind, status, dupOf string, selfPart int, start, end, updated string) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, title, kind, source_type, source_app, started_at, ended_at, duration_ms,
				status, summary, key_conclusions_json, tags_json, duplicate_of_session_id,
				self_participated, created_at, updated_at
			) VALUES (?, ?, ?, 'desktop_macos', 'tencent_meeting', ?, ?, 600000, ?, '摘要', '["结论1"]', '["测试"]', ?, ?, ?, ?)
		`, id, title, kind, start, end, status, dupOf, selfPart, start, updated); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
	}

	insertSess("s-meeting", "架构评审", SessionKindMeeting, "done", "", 1, "2026-12-26T02:00:00Z", "2026-12-26T02:10:00Z", "2026-12-26T02:15:00Z")
	insertSess("s-note", "散步闪念", SessionKindVoiceNote, "done", "", 1, "2026-12-26T05:00:00Z", "2026-12-26T05:05:00Z", "2026-12-26T05:10:00Z")
	insertSess("s-noise", "电视背景", SessionKindMediaOrNoise, "done", "", 1, "2026-12-26T03:00:00Z", "2026-12-26T03:10:00Z", "2026-12-26T03:15:00Z")
	insertSess("s-dup", "录音豆副本", SessionKindMeeting, "done", "s-meeting", 1, "2026-12-26T02:00:00Z", "2026-12-26T02:10:00Z", "2026-12-26T02:20:00Z")
	insertSess("s-non-self", "旁听噪音", SessionKindConversation, "done", "", 0, "2026-12-26T04:00:00Z", "2026-12-26T04:10:00Z", "2026-12-26T04:15:00Z")
	insertSess("s-queued", "处理中会议", SessionKindMeeting, "queued", "", 1, "2026-12-26T06:00:00Z", "2026-12-26T06:10:00Z", "2026-12-26T06:15:00Z")
	insertSess("s-other-day", "次日会议", SessionKindMeeting, "done", "", 1, "2026-12-27T02:00:00Z", "2026-12-27T02:10:00Z", "2026-12-27T02:15:00Z")

	from := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	eligible, maxUpd, err := store.ListDigestEligibleSessions(ctx, from, to)
	if err != nil {
		t.Fatalf("ListDigestEligibleSessions: %v", err)
	}
	if len(eligible) != 2 {
		t.Fatalf("eligible len = %d (%+v), want 2 (s-meeting, s-note)", len(eligible), eligible)
	}
	if eligible[0].ID != "s-meeting" || eligible[1].ID != "s-note" {
		t.Fatalf("eligible IDs = [%s, %s], want [s-meeting, s-note]", eligible[0].ID, eligible[1].ID)
	}
	wantMaxUpd := FormatTimestamp(time.Date(2026, 12, 26, 5, 10, 0, 0, time.UTC))
	if maxUpd != wantMaxUpd {
		t.Fatalf("maxUpdatedAt = %q, want %q", maxUpd, wantMaxUpd)
	}

	if err := store.DeleteDigest(ctx, DigestPeriodDaily, "2026-12-26"); err != nil {
		t.Fatalf("DeleteDigest: %v", err)
	}
	if _, ok, err := store.GetDigest(ctx, DigestPeriodDaily, "2026-12-26"); err != nil || ok {
		t.Fatalf("expected deleted digest to be absent, got ok=%v err=%v", ok, err)
	}
}
