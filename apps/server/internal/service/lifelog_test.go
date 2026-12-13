package service

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type fixedVecEmbedder struct{}

func (fixedVecEmbedder) Embed(_ context.Context, texts []string) (provider.EmbeddingResult, error) {
	vecs := make([][]float32, len(texts))
	for i := range texts {
		vecs[i] = []float32{1, 0, 0, 0}
	}
	return provider.EmbeddingResult{Model: "test-emb", Dim: 4, Vectors: vecs}, nil
}

func TestDailyTimelineTimezoneNoiseFoldingWallClockAndKindUpdate(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "lifelog_service.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	seed := []struct {
		id, title, kind, st, et, text string
	}{
		{"s1", "深夜灵感", db.SessionKindVoiceNote, "2026-12-12T17:00:00Z", "2026-12-12T17:01:00Z", "记一个全天候录音切片方案灵感"},
		{"s2", "上午评审会", db.SessionKindMeeting, "2026-12-13T02:00:00Z", "2026-12-13T03:00:00Z", "评审一下全天候录音切片方案"},
		{"s3", "背景播客", db.SessionKindMediaOrNoise, "2026-12-13T06:00:00Z", "2026-12-13T06:30:00Z", "播客提到全天候录音切片方案"},
		{"s4", "次日凌晨聊天", db.SessionKindConversation, "2026-12-13T17:00:00Z", "2026-12-13T17:10:00Z", "第二天继续聊全天候录音切片方案"},
	}
	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	for _, it := range seed {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
			VALUES (?, ?, ?, 'offline_bean', ?, ?, 60000, 'done', ?, ?, ?)
		`, it.id, it.title, it.kind, it.st, it.et, it.text, it.st, it.et); err != nil {
			t.Fatalf("seed session %s: %v", it.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 5000, 12500, ?, 0.95, ?)
		`, it.id, it.text, it.st); err != nil {
			t.Fatalf("seed segment %s: %v", it.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 5000, 12500, '["spk_0"]', ?, 'test-emb', 4, ?, ?)
		`, "ch-"+it.id, it.id, it.text, blob, it.st); err != nil {
			t.Fatalf("seed chunk %s: %v", it.id, err)
		}
	}

	svc, err := New(store, fixedVecEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	page1, err := svc.ListSessions(ctx, ListSessionsInput{
		Date:     "2026-12-13",
		Timezone: "Asia/Shanghai",
		Limit:    1,
	})
	if err != nil {
		t.Fatalf("ListSessions day page 1: %v", err)
	}
	if len(page1.Sessions) != 1 || page1.Sessions[0].SessionID != "s1" || !page1.HasMore || page1.HiddenNoiseCount != 1 {
		t.Fatalf("page1 = %+v, want s1, hasMore=true, hiddenNoise=1", page1)
	}
	page2, err := svc.ListSessions(ctx, ListSessionsInput{
		Date:     "2026-12-13",
		Timezone: "Asia/Shanghai",
		Limit:    1,
		Cursor:   page1.NextCursor,
	})
	if err != nil {
		t.Fatalf("ListSessions day page 2: %v", err)
	}
	if len(page2.Sessions) != 1 || page2.Sessions[0].SessionID != "s2" || page2.HasMore || page2.HiddenNoiseCount != 1 {
		t.Fatalf("page2 = %+v, want s2, hasMore=false, hiddenNoise=1", page2)
	}

	if _, err := svc.ListSessions(ctx, ListSessionsInput{
		Date:     "2026-12-13",
		Timezone: "Asia/Shanghai",
		Order:    "desc",
		Cursor:   page1.NextCursor,
	}); err == nil {
		t.Fatal("expected error when cursor order mismatches requested order")
	}

	withNoise, err := svc.ListSessions(ctx, ListSessionsInput{
		Date:         "2026-12-13",
		Timezone:     "+08:00",
		IncludeNoise: true,
	})
	if err != nil {
		t.Fatalf("ListSessions include_noise: %v", err)
	}
	if len(withNoise.Sessions) != 3 || withNoise.Sessions[2].SessionID != "s3" || withNoise.HiddenNoiseCount != 0 {
		t.Fatalf("withNoise = %+v", withNoise)
	}

	if _, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-13", From: "2026-12-13T00:00:00Z"}); err == nil {
		t.Fatal("expected error combining date and from")
	}
	if _, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-13-40"}); err == nil {
		t.Fatal("expected error for invalid date")
	}
	if _, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-13", Timezone: "Mars/Olympus"}); err == nil {
		t.Fatal("expected error for invalid timezone")
	}

	tp, err := svc.GetTranscriptPage(ctx, GetTranscriptPageInput{SessionID: "s2"})
	if err != nil {
		t.Fatalf("GetTranscriptPage: %v", err)
	}
	if tp.StartedAt != "2026-12-13T02:00:00Z" || len(tp.Entries) != 1 ||
		tp.Entries[0].StartAt != "2026-12-13T02:00:05Z" || tp.Entries[0].EndAt != "2026-12-13T02:00:12.5Z" {
		t.Fatalf("unexpected transcript wall clock: %+v", tp)
	}

	searchDefault, err := svc.SearchMemories(ctx, SearchMemoriesInput{
		Query:    "全天候录音切片方案",
		Date:     "2026-12-13",
		Timezone: "Asia/Shanghai",
	})
	if err != nil {
		t.Fatalf("SearchMemories default: %v", err)
	}
	if searchDefault.Total != 2 || searchDefault.HiddenNoiseCount != 1 {
		t.Fatalf("searchDefault = (total=%d hidden=%d), want (2, 1): %+v", searchDefault.Total, searchDefault.HiddenNoiseCount, searchDefault.Results)
	}
	for _, h := range searchDefault.Results {
		if h.SessionID == "s3" || h.SessionID == "s4" {
			t.Fatalf("unexpected session %s in default search", h.SessionID)
		}
		if h.StartAt == "" || h.EndAt == "" || h.Kind == "" {
			t.Fatalf("missing wall-clock or kind on search hit: %+v", h)
		}
	}

	semDefault, err := svc.SearchMemories(ctx, SearchMemoriesInput{
		Query:    "completely_unrelated_lexical_token",
		Date:     "2026-12-13",
		Timezone: "Asia/Shanghai",
	})
	if err != nil {
		t.Fatalf("SearchMemories semantic default: %v", err)
	}
	if semDefault.Total != 2 || semDefault.HiddenNoiseCount != 1 {
		t.Fatalf("semantic default = (total=%d hidden=%d), want (2, 1): %+v", semDefault.Total, semDefault.HiddenNoiseCount, semDefault.Results)
	}
	semWithNoise, err := svc.SearchMemories(ctx, SearchMemoriesInput{
		Query:        "completely_unrelated_lexical_token",
		Date:         "2026-12-13",
		Timezone:     "Asia/Shanghai",
		IncludeNoise: true,
	})
	if err != nil || semWithNoise.Total != 3 || semWithNoise.HiddenNoiseCount != 0 {
		t.Fatalf("semantic include_noise = (%+v, %v), want total=3 hidden=0", semWithNoise, err)
	}

	stOut, err := svc.GetVoiceStats(ctx, GetVoiceStatsInput{
		Period: "custom",
		From:   "2026-12-12T16:00:00Z",
		To:     "2026-12-13T15:59:59Z",
	})
	if err != nil {
		t.Fatalf("GetVoiceStats: %v", err)
	}
	if stOut.SessionCount != 2 || stOut.HiddenNoiseCount != 1 || stOut.ByKind[db.SessionKindMeeting].SessionCount != 1 || stOut.ByKind[db.SessionKindVoiceNote].SessionCount != 1 {
		t.Fatalf("unexpected voice stats: %+v", stOut)
	}

	updated, err := svc.UpdateSession(ctx, "s3", UpdateSessionInput{Kind: new(db.SessionKindConversation)})
	if err != nil || updated.Kind != db.SessionKindConversation {
		t.Fatalf("UpdateSession kind = (%+v, %v)", updated, err)
	}
	if _, err := svc.UpdateSession(ctx, "s3", UpdateSessionInput{Kind: new("bogus")}); err == nil {
		t.Fatal("expected error for invalid kind")
	}
}

func TestUpdateSessionKindConflictDuringActiveJob(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "kind_conflict.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	ts := "2026-12-13T10:00:00Z"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-busy', 'Busy', 'conversation', 'offline_bean', ?, ?, 60000, 'processing', ?, ?)
	`, ts, ts, ts, ts); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-busy', 's-busy', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 60000, 'sha-busy', 100, 'archive/2026/12/b.wav', '{}', ?)
	`, ts, ts, ts); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, created_at, updated_at)
		VALUES ('j-busy', 's-busy', 'a-busy', 'transcribe', 'queued', 'ingested', ?, ?)
	`, ts, ts); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	svc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	_, err = svc.UpdateSession(ctx, "s-busy", UpdateSessionInput{Kind: new(db.SessionKindMeeting)})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("UpdateSession kind during active job err = %v, want ErrConflict", err)
	}
}

func TestMidnightBoundariesDSTTimezoneValidationAndSubMillisecondPagination(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "boundaries.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	blob := pipeline.EncodeFloat32Blob([]float32{1, 0, 0, 0})
	seedRows := []struct {
		id, st, et, text string
	}{
		{"prev-ends-midnight", "2026-12-12T23:00:00Z", "2026-12-13T00:00:00Z", "跨零点前结束的会议"},
		{"starts-midnight", "2026-12-13T00:00:00Z", "2026-12-13T00:10:00Z", "零点整开始的会议"},
		{"subms-early", "2026-12-13T12:00:00.000021Z", "2026-12-13T12:01:00Z", "微秒级早事件"},
		{"subms-late", "2026-12-13T12:00:00.000451Z", "2026-12-13T12:01:00Z", "微秒级晚事件"},
	}
	for _, r := range seedRows {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, summary, created_at, updated_at)
			VALUES (?, ?, 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?, ?)
		`, r.id, r.id, r.st, r.et, r.text, r.st, r.et); err != nil {
			t.Fatalf("seed session %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES (?, 0, 'spk_0', 'mixed', 0, 5000, ?, 0.95, ?)
		`, r.id, r.text, r.st); err != nil {
			t.Fatalf("seed segment %s: %v", r.id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO semantic_chunks (id, session_id, chunk_index, start_ms, end_ms, speaker_labels_json, text, embedding_model, embedding_dim, embedding_blob, created_at)
			VALUES (?, ?, 0, 0, 5000, '["spk_0"]', ?, 'test-emb', 4, ?, ?)
		`, "ch-"+r.id, r.id, r.text, blob, r.st); err != nil {
			t.Fatalf("seed chunk %s: %v", r.id, err)
		}
	}

	svc, err := New(store, fixedVecEmbedder{})
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	dec12List, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-12", Timezone: "UTC"})
	if err != nil {
		t.Fatalf("ListSessions dec12: %v", err)
	}
	if len(dec12List.Sessions) != 1 || dec12List.Sessions[0].SessionID != "prev-ends-midnight" {
		t.Fatalf("dec12 sessions = %+v, want only prev-ends-midnight", dec12List.Sessions)
	}

	dec13List, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-13", Timezone: "UTC"})
	if err != nil {
		t.Fatalf("ListSessions dec13: %v", err)
	}
	if len(dec13List.Sessions) != 3 ||
		dec13List.Sessions[0].SessionID != "starts-midnight" ||
		dec13List.Sessions[1].SessionID != "subms-early" ||
		dec13List.Sessions[2].SessionID != "subms-late" {
		t.Fatalf("dec13 asc sessions = %+v", dec13List.Sessions)
	}

	ftsSvc, err := New(store, nil)
	if err != nil {
		t.Fatalf("service.New fts: %v", err)
	}

	dec12Search, err := ftsSvc.SearchMemories(ctx, SearchMemoriesInput{Query: "会议", Date: "2026-12-12", Timezone: "UTC"})
	if err != nil || dec12Search.Total != 1 || dec12Search.Results[0].SessionID != "prev-ends-midnight" {
		t.Fatalf("dec12 search = (%+v, %v), want only prev-ends-midnight", dec12Search, err)
	}
	dec13Search, err := ftsSvc.SearchMemories(ctx, SearchMemoriesInput{Query: "会议", Date: "2026-12-13", Timezone: "UTC"})
	if err != nil || dec13Search.Total != 1 || dec13Search.Results[0].SessionID != "starts-midnight" {
		t.Fatalf("dec13 search = (%+v, %v), want only starts-midnight", dec13Search, err)
	}

	dec12Sem, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "semantic_only_boundary_probe", Date: "2026-12-12", Timezone: "UTC"})
	if err != nil || dec12Sem.Total != 1 || dec12Sem.Results[0].SessionID != "prev-ends-midnight" {
		t.Fatalf("dec12 semantic = (%+v, %v), want only prev-ends-midnight", dec12Sem, err)
	}
	dec13Sem, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "semantic_only_boundary_probe", Date: "2026-12-13", Timezone: "UTC"})
	if err != nil || dec13Sem.Total != 3 {
		t.Fatalf("dec13 semantic = (%+v, %v), want 3", dec13Sem, err)
	}
	for _, h := range dec13Sem.Results {
		if h.SessionID == "prev-ends-midnight" {
			t.Fatalf("prev-ends-midnight leaked into dec13 semantic search")
		}
	}

	for _, order := range []string{"asc", "desc"} {
		p1, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-13", Timezone: "UTC", Order: order, Limit: 2})
		if err != nil || len(p1.Sessions) != 2 || !p1.HasMore {
			t.Fatalf("sub-ms page1 (%s) = (%+v, %v)", order, p1, err)
		}
		p2, err := svc.ListSessions(ctx, ListSessionsInput{Date: "2026-12-13", Timezone: "UTC", Order: order, Limit: 2, Cursor: p1.NextCursor})
		if err != nil || len(p2.Sessions) != 1 || p2.HasMore {
			t.Fatalf("sub-ms page2 (%s) = (%+v, %v)", order, p2, err)
		}
		gotOrder := []string{p1.Sessions[0].SessionID, p1.Sessions[1].SessionID, p2.Sessions[0].SessionID}
		wantOrder := []string{"starts-midnight", "subms-early", "subms-late"}
		if order == "desc" {
			wantOrder = []string{"subms-late", "subms-early", "starts-midnight"}
		}
		for i := range wantOrder {
			if gotOrder[i] != wantOrder[i] {
				t.Fatalf("order=%s got=%v want=%v", order, gotOrder, wantOrder)
			}
		}
	}

	santiagoStart, santiagoNext, err := resolveDayWindow("2026-09-06", "America/Santiago")
	if err != nil {
		t.Fatalf("resolveDayWindow America/Santiago 2026-09-06: %v", err)
	}
	wantSantiagoStart := time.Date(2026, 9, 6, 4, 0, 0, 0, time.UTC)
	wantSantiagoNext := time.Date(2026, 9, 7, 3, 0, 0, 0, time.UTC)
	if !santiagoStart.Equal(wantSantiagoStart) || !santiagoNext.Equal(wantSantiagoNext) {
		t.Fatalf("America/Santiago 2026-09-06 window = [%s, %s), want [%s, %s)",
			santiagoStart.Format(time.RFC3339), santiagoNext.Format(time.RFC3339),
			wantSantiagoStart.Format(time.RFC3339), wantSantiagoNext.Format(time.RFC3339))
	}
	prevStart, prevNext, err := resolveDayWindow("2026-09-05", "America/Santiago")
	if err != nil {
		t.Fatalf("resolveDayWindow America/Santiago 2026-09-05: %v", err)
	}
	if !prevNext.Equal(santiagoStart) || prevNext.Sub(prevStart) != 24*time.Hour {
		t.Fatalf("America/Santiago 2026-09-05 window = [%s, %s) not contiguous with 2026-09-06 start %s",
			prevStart.Format(time.RFC3339), prevNext.Format(time.RFC3339), santiagoStart.Format(time.RFC3339))
	}

	for _, badTZ := range []string{"++8:00", "+08:+1", "+-1:00", "+24:00", "+08:60"} {
		if _, err := parseTimezoneLocation(badTZ); err == nil {
			t.Fatalf("expected invalid timezone %q to be rejected", badTZ)
		}
	}
}
