package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestHotwordMiningFilterIdempotencyAcceptAndIgnore(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "hotword-mining.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	// Seed 3 sessions.
	for _, sid := range []string{"s1", "s2", "s3"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'offline_bean', ?, ?, 10000, 'done', ?, ?)
		`, sid, "Session "+sid, nowStr, nowStr, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", sid, err)
		}
	}

	// Verify noise filter rejects stopwords, punctuation, numbers, 1-rune, >16-rune, and speaker labels.
	noiseCases := [][2]string{
		{"啊", "的"},
		{"我们啊", "我们"},
		{"teh", "the"},
		{"，", "。"},
		{"一百", "2026"},
		{"十二", "一二三"},
		{"错词", "这是一个超过了十六个汉字长度的整句重写内容测试"},
		{"说话人", "spk_0"},
		{"我的", "[我]"},
		{"模糊", "[Hard Speech]"},
	}
	for _, nc := range noiseCases {
		if IsHotwordSuggestionCandidate(nc[0], nc[1]) {
			t.Errorf("IsHotwordSuggestionCandidate(%q, %q) = true, want false", nc[0], nc[1])
		}
	}
	if !IsHotwordSuggestionCandidate("太瑞", "Tauri") {
		t.Error("expected Tauri to be accepted as candidate")
	}
	if !IsHotwordSuggestionCandidate("奥格欧帕斯", "Ogg Opus") {
		t.Error("expected Ogg Opus to be accepted as candidate")
	}

	// Session 1: repeated corrections of the same term within 1 session should count as 1 session (below threshold 2).
	if err := store.RecordCorrectionGlossaryHits(ctx, "s1", []CorrectionGlossaryHit{
		{From: "太瑞", To: "Tauri", Occurrences: 3},
		{From: "泰瑞", To: "tauri", Occurrences: 2},
		{From: "克里斯普", To: "CrispASR", Occurrences: 1},
		{From: "我们啊", To: "我们", Occurrences: 5}, // stopword: must be filtered out
	}, now); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits s1: %v", err)
	}
	// Re-running s1 is idempotent and must not bump occurrence_count to 2.
	if err := store.RecordCorrectionGlossaryHits(ctx, "s1", []CorrectionGlossaryHit{
		{From: "太瑞", To: "Tauri", Occurrences: 3},
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits s1 retry: %v", err)
	}

	sugs, err := store.ListHotwordSuggestions(ctx, 2, 10)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions after s1: %v", err)
	}
	if len(sugs) != 0 {
		t.Fatalf("expected 0 suggestions after single session, got %+v", sugs)
	}

	// Session 2: second distinct session triggers threshold >= 2 for both Tauri and CrispASR.
	if err := store.RecordCorrectionGlossaryHits(ctx, "s2", []CorrectionGlossaryHit{
		{From: "太瑞", To: "Tauri", Occurrences: 1},
		{From: "克里斯普", To: "CrispASR", Occurrences: 1},
		{From: "我们啊", To: "我们", Occurrences: 4},
	}, now.Add(time.Hour)); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits s2: %v", err)
	}

	sugs, err = store.ListHotwordSuggestions(ctx, 2, 10)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions after s2: %v", err)
	}
	if len(sugs) != 2 {
		t.Fatalf("expected 2 suggestions after 2 sessions, got %+v", sugs)
	}
	if sugs[0].Term != "Tauri" || sugs[0].OccurrenceCount != 2 || sugs[0].Status != HotwordSuggestionStatusPending {
		t.Fatalf("unexpected top suggestion: %+v", sugs[0])
	}
	if len(sugs[0].SourceVariants) < 2 {
		t.Fatalf("expected multiple source_variants for Tauri, got %+v", sugs[0].SourceVariants)
	}

	// Accept Tauri: adds to hotwords, deduplicates on second accept, marks accepted.
	added, hotwords, err := store.AcceptHotwordSuggestion(ctx, "Tauri", now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("AcceptHotwordSuggestion Tauri: %v", err)
	}
	if added != 1 || len(hotwords) != 1 || hotwords[0].Term != "Tauri" {
		t.Fatalf("AcceptHotwordSuggestion = (added=%d, hotwords=%+v)", added, hotwords)
	}
	addedDup, hotwordsDup, err := store.AcceptHotwordSuggestion(ctx, "tauri", now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("AcceptHotwordSuggestion dup tauri: %v", err)
	}
	if addedDup != 0 || len(hotwordsDup) != 1 {
		t.Fatalf("expected case-insensitive dedup on accept, got added=%d len=%d", addedDup, len(hotwordsDup))
	}

	// Ignore CrispASR: marks ignored and MUST NOT re-appear even after session 3 hits it again.
	if err := store.IgnoreHotwordSuggestion(ctx, "CrispASR", now.Add(2*time.Hour)); err != nil {
		t.Fatalf("IgnoreHotwordSuggestion CrispASR: %v", err)
	}
	if err := store.RecordCorrectionGlossaryHits(ctx, "s3", []CorrectionGlossaryHit{
		{From: "克里斯普", To: "CrispASR", Occurrences: 2},
		{From: "太瑞", To: "Tauri", Occurrences: 1},
	}, now.Add(3*time.Hour)); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits s3: %v", err)
	}

	sugsAfter, err := store.ListHotwordSuggestions(ctx, 2, 10)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions after accept+ignore+s3: %v", err)
	}
	if len(sugsAfter) != 0 {
		t.Fatalf("expected 0 pending suggestions after accept+ignore, got %+v", sugsAfter)
	}

	// Verify hotword_suggestions status column directly in SQLite.
	var tauriStatus, crispStatus string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM hotword_suggestions WHERE normalized_key = 'tauri'`).Scan(&tauriStatus); err != nil {
		t.Fatalf("query tauri status: %v", err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM hotword_suggestions WHERE normalized_key = 'crispasr'`).Scan(&crispStatus); err != nil {
		t.Fatalf("query crispasr status: %v", err)
	}
	if tauriStatus != HotwordSuggestionStatusAccepted || crispStatus != HotwordSuggestionStatusIgnored {
		t.Fatalf("statuses = (tauri:%q, crispasr:%q), want (accepted, ignored)", tauriStatus, crispStatus)
	}
}

func TestHotwordMiningWhitespaceParityGoAndSQL(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "hotword-ws.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)
	for _, sid := range []string{"s1", "s2"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'offline_bean', ?, ?, 10000, 'done', ?, ?)
		`, sid, sid, nowStr, nowStr, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", sid, err)
		}
	}

	// Double-spaced term recorded across 2 sessions must collapse whitespace consistently and surface.
	if err := store.RecordCorrectionGlossaryHits(ctx, "s1", []CorrectionGlossaryHit{
		{From: "奥格欧帕斯", To: "Ogg  Opus", Occurrences: 1},
	}, now); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits s1: %v", err)
	}
	if err := store.RecordCorrectionGlossaryHits(ctx, "s2", []CorrectionGlossaryHit{
		{From: "奥格欧帕斯", To: "Ogg   Opus", Occurrences: 1},
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordCorrectionGlossaryHits s2: %v", err)
	}

	sugs, err := store.ListHotwordSuggestions(ctx, 2, 10)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions: %v", err)
	}
	if len(sugs) != 1 || sugs[0].Term != "Ogg Opus" || sugs[0].OccurrenceCount != 2 {
		t.Fatalf("expected Ogg Opus with count 2, got %+v", sugs)
	}

	// Simulate legacy uncollapsed hotword row "Ogg  Opus" already in hotwords -> must hide suggestion and dedup accept.
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO hotwords (term, created_at) VALUES ('Ogg  Opus', ?)`, nowStr); err != nil {
		t.Fatalf("seed legacy double-space hotword: %v", err)
	}
	sugsHidden, err := store.ListHotwordSuggestions(ctx, 2, 10)
	if err != nil {
		t.Fatalf("ListHotwordSuggestions with legacy hotword: %v", err)
	}
	if len(sugsHidden) != 0 {
		t.Fatalf("expected 0 suggestions when legacy double-spaced hotword exists, got %+v", sugsHidden)
	}
	added, items, err := store.AcceptHotwordSuggestion(ctx, "Ogg Opus", now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("AcceptHotwordSuggestion with legacy hotword: %v", err)
	}
	if added != 0 || len(items) != 1 {
		t.Fatalf("expected whitespace-normalized dedup (added=0, len=1), got added=%d len=%d", added, len(items))
	}

	// Regression (R2 #2): legacy double-spaced and full-width-spaced hotwords can be deleted cleanly.
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO hotwords (term, created_at) VALUES ('Seed　ASR', ?)`, nowStr); err != nil {
		t.Fatalf("seed legacy full-width space hotword: %v", err)
	}
	deleted, afterDel, err := store.DeleteHotwords(ctx, []string{"Ogg  Opus", "Seed　ASR"})
	if err != nil {
		t.Fatalf("DeleteHotwords legacy spaced terms: %v", err)
	}
	if deleted != 2 || len(afterDel) != 0 {
		t.Fatalf("DeleteHotwords legacy spaced terms = (deleted=%d, remaining=%+v), want (2, [])", deleted, afterDel)
	}
}

func TestRecomputeSessionSelfParticipatedRules(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "self-part.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	nowStr := FormatTimestamp(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))

	seedSession := func(id, layout string, speakers []SessionSpeaker) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES (?, ?, 'desktop_macos', ?, ?, 20000, ?, 'done', ?, ?)
		`, id, id, nowStr, nowStr, "a-"+id, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 'primary', 'desktop_macos', ?, ?, ?, 20000, ?, 100, 'archive/a.ogg', '{}', ?)
		`, "a-"+id, id, layout, nowStr, nowStr, "sha-"+id, nowStr); err != nil {
			t.Fatalf("seed asset %s: %v", id, err)
		}
		for _, sp := range speakers {
			var spkID any
			if sp.SpeakerID != "" {
				spkID = sp.SpeakerID
			}
			if _, err := store.Writer().ExecContext(ctx, `
				INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 0.5, ?, ?)
			`, id, sp.SpeakerLabel, spkID, sp.DisplayName, sp.TalkDurationMs, sp.TurnCount, sp.ResolutionSource, nowStr); err != nil {
				t.Fatalf("seed speaker %s/%s: %v", id, sp.SpeakerLabel, err)
			}
		}
	}

	recompute := func(id, modelID string) bool {
		t.Helper()
		var got bool
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			var err error
			got, err = RecomputeSessionSelfParticipatedTx(ctx, tx, id, modelID, nowStr)
			return err
		}); err != nil {
			t.Fatalf("RecomputeSessionSelfParticipatedTx(%s): %v", id, err)
		}
		sess, err := store.GetSession(ctx, id)
		if err != nil {
			t.Fatalf("GetSession(%s): %v", id, err)
		}
		if sess.SelfParticipated != got {
			t.Fatalf("persisted self_participated=%v != returned %v", sess.SelfParticipated, got)
		}
		return got
	}

	// 1. Dual-track with remote speech only (left channel silent) -> false.
	seedSession("s-dual-silent", "dual_me_remote", []SessionSpeaker{
		{SpeakerLabel: "spk_0", TalkDurationMs: 12000, TurnCount: 3},
	})
	if got := recompute("s-dual-silent", ""); got {
		t.Fatal("dual-track with self_talk_ms==0 and remote speech should be self_participated=false")
	}

	// 2. Dual-track with [我] speech -> true.
	seedSession("s-dual-active", "dual_me_remote", []SessionSpeaker{
		{SpeakerLabel: SelfSpeakerLabel, TalkDurationMs: 4000, TurnCount: 2},
		{SpeakerLabel: "spk_0", TalkDurationMs: 12000, TurnCount: 3},
	})
	if got := recompute("s-dual-active", ""); !got {
		t.Fatal("dual-track with [我] speech should be self_participated=true")
	}

	// 3. Mono without voiceprint attempt -> MUST stay true.
	seedSession("s-mono-novp", "mono_mixed", []SessionSpeaker{
		{SpeakerLabel: "spk_0", TalkDurationMs: 15000, TurnCount: 4},
	})
	if got := recompute("s-mono-novp", "wespeaker-v1"); !got {
		t.Fatal("mono without voiceprint completion must stay self_participated=true")
	}

	// 4. Mono with voiceprint completed ('done'), but NO verified [我] gallery -> MUST stay true.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		return RecordVoiceprintAttemptTx(ctx, tx, "s-mono-novp", "wespeaker-v1", "done", nowStr)
	}); err != nil {
		t.Fatalf("RecordVoiceprintAttemptTx: %v", err)
	}
	if got := recompute("s-mono-novp", "wespeaker-v1"); !got {
		t.Fatal("mono without verified [我] gallery must stay self_participated=true")
	}

	// 5. Create verified [我] voiceprint gallery -> now mono with done attempt & self_talk_ms==0 flips to false!
	var selfSpeakerID string
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		selfSpeakerID = selfSpk.ID
		return UpsertSpeakerEmbeddingTx(ctx, tx, SpeakerEmbedding{
			ID: "emb-self-1", SpeakerID: selfSpk.ID, SessionID: "s-dual-active",
			SpeakerLabel: SelfSpeakerLabel, SourceType: "desktop_macos", ModelID: "wespeaker-v1",
			Dim: 4, VectorBlob: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
			SpeechMs: 10000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr,
		}, 10)
	}); err != nil {
		t.Fatalf("seed verified self embedding: %v", err)
	}
	if got := recompute("s-mono-novp", "wespeaker-v1"); got {
		t.Fatal("mono with completed voiceprint + verified [我] gallery + self_talk_ms==0 should become self_participated=false")
	}

	// 6. Binding spk_0 to selfSpeakerID flips s-mono-novp back to true!
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE session_speakers SET speaker_id = ?, display_name = '我', resolution_source = 'manual'
		WHERE session_id = 's-mono-novp' AND speaker_label = 'spk_0'
	`, selfSpeakerID); err != nil {
		t.Fatalf("bind self speaker: %v", err)
	}
	if got := recompute("s-mono-novp", "wespeaker-v1"); !got {
		t.Fatal("binding spk_0 to is_self=1 must restore self_participated=true")
	}
}

func TestAggregateClusterNameSuggestionsSQL(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "cluster-hints.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	nowStr := FormatTimestamp(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC))
	for _, sid := range []string{"s1", "s2", "s3", "s4", "s5"} {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES (?, ?, 'offline_bean', ?, ?, 10000, 'done', ?, ?)
		`, sid, sid, nowStr, nowStr, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", sid, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES (?, 'spk_0', '', 5000, 1, 0.5, ?)
		`, sid, nowStr); err != nil {
			t.Fatalf("seed speaker %s: %v", sid, err)
		}
	}

	// Cluster A (s1, s2, s3): "萌姐" hits 3 sessions (conf 0.9, 0.8, 0.7 -> avg 0.8); "错误名" rejected in s1 & s2.
	// Cluster B (s4, s5): tie 1 vs 1 between "小李" (conf 0.65) and "阿哲" (conf 0.92) -> "阿哲" wins tie-break!
	drafts := []struct {
		id, sid, payload, status, src string
	}{
		{"d1", "s1", `{"speaker_label":"spk_0","display_name":"萌姐","confidence":0.9}`, "pending_review", "pipeline"},
		{"d2", "s2", `{"speaker_label":"spk_0","display_name":"萌姐","confidence":0.8}`, "pending_review", "pipeline"},
		{"d3", "s3", `{"speaker_label":"spk_0","display_name":"萌姐","confidence":0.7}`, "pending_review", "external"},
		{"d4", "s1", `{"speaker_label":"spk_0","display_name":"错误名","confidence":0.95}`, "rejected", "pipeline"},
		{"d5", "s2", `{"speaker_label":"spk_0","display_name":"错误名","confidence":0.95}`, "rejected", "pipeline"},
		{"d6", "s4", `{"speaker_label":"spk_0","display_name":"小李","confidence":0.65}`, "pending_review", "pipeline"},
		{"d7", "s5", `{"speaker_label":"spk_0","display_name":"阿哲","confidence":0.92}`, "pending_review", "pipeline"},
	}
	for _, d := range drafts {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at)
			VALUES (?, ?, 'rename_speaker', ?, 'diff', 'hint', ?, ?, ?)
		`, d.id, d.sid, d.payload, d.status, d.src, nowStr); err != nil {
			t.Fatalf("seed draft %s: %v", d.id, err)
		}
	}

	got, err := store.AggregateClusterNameSuggestions(ctx, []ClusterMemberRef{
		{ClusterID: "cl-a", SessionID: "s1", SpeakerLabel: "spk_0"},
		{ClusterID: "cl-a", SessionID: "s2", SpeakerLabel: "spk_0"},
		{ClusterID: "cl-a", SessionID: "s3", SpeakerLabel: "spk_0"},
		{ClusterID: "cl-b", SessionID: "s4", SpeakerLabel: "spk_0"},
		{ClusterID: "cl-b", SessionID: "s5", SpeakerLabel: "spk_0"},
	})
	if err != nil {
		t.Fatalf("AggregateClusterNameSuggestions: %v", err)
	}

	a := got["cl-a"]
	if len(a) != 1 || a[0].DisplayName != "萌姐" || a[0].HitSessions != 3 || a[0].AvgConfidence != 0.8 {
		t.Fatalf("cluster A suggestions = %+v, want [{萌姐 3 0.8}] (rejected must be excluded)", a)
	}
	b := got["cl-b"]
	if len(b) != 2 || b[0].DisplayName != "阿哲" || b[0].HitSessions != 1 || b[0].AvgConfidence != 0.92 {
		t.Fatalf("cluster B tie-break suggestions = %+v, want 阿哲 ranked first", b)
	}
}

func TestRecomputeSessionSelfParticipatedPendingSelfDrafts(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "self-part-drafts.db")
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	nowStr := FormatTimestamp(time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC))

	// Seed canonical self speaker + verified self gallery for wespeaker-v1.
	var selfID string
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-self-gallery', 'self gallery', 'offline_bean', ?, ?, 20000, 'done', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed s-self-gallery: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := EnsureSelfSpeakerTx(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		selfID = selfSpk.ID
		return UpsertSpeakerEmbeddingTx(ctx, tx, SpeakerEmbedding{
			ID: "emb-self-1", SpeakerID: selfID, SessionID: "s-self-gallery",
			SpeakerLabel: SelfSpeakerLabel, SourceType: "offline_bean", ModelID: "wespeaker-v1",
			Dim: 4, VectorBlob: []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
			SpeechMs: 12000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr,
		}, 10)
	}); err != nil {
		t.Fatalf("seed self gallery: %v", err)
	}

	seedMonoDone := func(id, layout string) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES (?, ?, 'offline_bean', ?, ?, 60000, ?, 'done', ?, ?)
		`, id, id, nowStr, nowStr, "a-"+id, nowStr, nowStr); err != nil {
			t.Fatalf("seed session %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES (?, ?, 'primary', 'offline_bean', ?, ?, ?, 60000, ?, 100, 'archive/a.ogg', '{}', ?)
		`, "a-"+id, id, layout, nowStr, nowStr, "sha-"+id, nowStr); err != nil {
			t.Fatalf("seed asset %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, updated_at)
			VALUES (?, 'spk_0', '', 30000, 10, 1.0, '', ?)
		`, id, nowStr); err != nil {
			t.Fatalf("seed speaker %s: %v", id, err)
		}
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			return RecordVoiceprintAttemptTx(ctx, tx, id, "wespeaker-v1", "done", nowStr)
		}); err != nil {
			t.Fatalf("record vp attempt %s: %v", id, err)
		}
	}

	addDraft := func(id, sid, editType, status, source, payload string) {
		t.Helper()
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, created_at)
			VALUES (?, ?, ?, ?, 'diff', 'reason', ?, ?, ?)
		`, id, sid, editType, payload, status, source, nowStr); err != nil {
			t.Fatalf("seed draft %s: %v", id, err)
		}
	}

	recompute := func(sid string) bool {
		t.Helper()
		var got bool
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			var err error
			got, err = RecomputeSessionSelfParticipatedTx(ctx, tx, sid, "wespeaker-v1", nowStr)
			return err
		}); err != nil {
			t.Fatalf("RecomputeSessionSelfParticipatedTx(%s): %v", sid, err)
		}
		return got
	}

	// 1. Direct pending rename_speaker draft targeting [我] (e.g. 0.62 below 0.72 auto-bind) -> stays true.
	seedMonoDone("s-direct-self", "mono_mixed")
	addDraft("d-direct-self", "s-direct-self", "rename_speaker", "pending_review", "voiceprint",
		`{"speaker_label":"spk_0","display_name":"我","speaker_id":"`+selfID+`","confidence":0.6175,"margin":0.1}`)
	if !recompute("s-direct-self") {
		t.Fatal("mono session with pending voiceprint draft -> [我] must stay self_participated=true")
	}

	// 2. Contested runner-up [我] candidate within margin (noisy lunch: 0.5509 vs 0.5269, gap 0.024 <= 0.08) -> stays true.
	seedMonoDone("s-contested-self", "mono_mixed")
	addDraft("d-contested-self", "s-contested-self", "rename_speaker", "pending_review", "voiceprint",
		`{"speaker_label":"spk_0","display_name":"蔺心所","speaker_id":"spk-other","confidence":0.5509,"margin":0.024,"candidates":[{"speaker_id":"spk-other","display_name":"蔺心所","score":0.5509},{"speaker_id":"`+selfID+`","display_name":"我","is_self":true,"score":0.5269}]}`)
	if !recompute("s-contested-self") {
		t.Fatal("mono session with contested runner-up [我] candidate (0.55 vs 0.53) must stay self_participated=true")
	}

	// 3. Runner-up [我] clearing draft threshold (0.57 >= 0.55) while #1 is below high threshold (0.68 < 0.72) -> stays true.
	seedMonoDone("s-strong-runnerup", "mono_mixed")
	addDraft("d-strong-runnerup", "s-strong-runnerup", "rename_speaker", "pending_review", "voiceprint",
		`{"speaker_label":"spk_0","display_name":"同事","speaker_id":"spk-other","confidence":0.68,"margin":0.11,"candidates":[{"speaker_id":"spk-other","display_name":"同事","score":0.68},{"speaker_id":"`+selfID+`","display_name":"我","is_self":true,"score":0.57}]}`)
	if !recompute("s-strong-runnerup") {
		t.Fatal("mono session with runner-up [我] >= 0.55 and #1 < 0.72 must stay self_participated=true")
	}

	// 4. Genuine non-self session where [我] is far behind (0.76 vs 0.30) -> MUST fold to false.
	seedMonoDone("s-clear-colleague", "mono_mixed")
	addDraft("d-clear-colleague", "s-clear-colleague", "rename_speaker", "pending_review", "voiceprint",
		`{"speaker_label":"spk_0","display_name":"蔺心所","speaker_id":"spk-other","confidence":0.7616,"margin":0.048,"candidates":[{"speaker_id":"spk-other","display_name":"蔺心所","score":0.7616},{"speaker_id":"`+selfID+`","display_name":"我","is_self":true,"score":0.30}]}`)
	if recompute("s-clear-colleague") {
		t.Fatal("mono session where [我] scored 0.30 vs 0.76 must fold to self_participated=false")
	}

	// 5. High-confidence non-self match (0.85 >= 0.72) beating [我] (0.56) by wide margin (0.29 > 0.08) -> MUST fold to false.
	seedMonoDone("s-highconf-other", "mono_mixed")
	addDraft("d-highconf-other", "s-highconf-other", "rename_speaker", "pending_review", "voiceprint",
		`{"speaker_label":"spk_0","display_name":"同事","speaker_id":"spk-other","confidence":0.85,"margin":0.29,"candidates":[{"speaker_id":"spk-other","display_name":"同事","score":0.85},{"speaker_id":"`+selfID+`","display_name":"我","is_self":true,"score":0.56}]}`)
	if recompute("s-highconf-other") {
		t.Fatal("mono session with high-confidence non-self match (0.85 vs 0.56) must fold to self_participated=false")
	}

	// 6. Non-rename_speaker pending drafts (update_title) and rejected self drafts must NOT prevent folding.
	seedMonoDone("s-rejected-self", "mono_mixed")
	addDraft("d-rejected-self", "s-rejected-self", "rename_speaker", "rejected", "voiceprint",
		`{"speaker_label":"spk_0","display_name":"我","speaker_id":"`+selfID+`","confidence":0.62}`)
	addDraft("d-title", "s-rejected-self", "update_title", "pending_review", "pipeline", `{"title":"午饭"}`)
	if recompute("s-rejected-self") {
		t.Fatal("mono session with only rejected self draft and pending title draft must fold to self_participated=false")
	}

	// 7. Dual-track recording with silent [我] track still folds even if a pending rename draft exists.
	seedMonoDone("s-dual-silent", "dual_me_remote")
	addDraft("d-dual", "s-dual-silent", "rename_speaker", "pending_review", "external",
		`{"speaker_label":"spk_0","display_name":"我"}`)
	if recompute("s-dual-silent") {
		t.Fatal("dual_me_remote with zero left-track speech must remain self_participated=false")
	}

	// 8. Startup schema reconciliation heals pre-existing DB rows that were wrongly folded to 0 before upgrade.
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET self_participated = 0 WHERE id IN ('s-direct-self', 's-contested-self', 's-clear-colleague', 's-dual-silent')
	`); err != nil {
		t.Fatalf("simulate legacy folded rows: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close before reopen: %v", err)
	}

	reopened, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	defer reopened.Close()

	for _, tc := range []struct {
		sid  string
		want bool
	}{
		{"s-direct-self", true},
		{"s-contested-self", true},
		{"s-clear-colleague", false},
		{"s-dual-silent", false},
	} {
		sess, err := reopened.GetSession(ctx, tc.sid)
		if err != nil {
			t.Fatalf("reopened GetSession(%s): %v", tc.sid, err)
		}
		if sess.SelfParticipated != tc.want {
			t.Fatalf("after InitSchema reconcile, session %s self_participated=%v, want %v", tc.sid, sess.SelfParticipated, tc.want)
		}
	}
}
