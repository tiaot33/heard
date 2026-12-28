package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestRetentionPresetsAndCRUD(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	cfg, err := store.EnsureRetentionPresets(ctx, now)
	if err != nil {
		t.Fatalf("EnsureRetentionPresets: %v", err)
	}
	if cfg.Enabled {
		t.Fatal("default retention schedule must be disabled")
	}
	if cfg.CronExpr != DefaultRetentionCronExpr {
		t.Fatalf("default cron_expr = %q, want %q", cfg.CronExpr, DefaultRetentionCronExpr)
	}
	if !cfg.PresetsSeeded {
		t.Fatal("expected PresetsSeeded=true")
	}

	rules, err := store.ListRetentionRules(ctx)
	if err != nil {
		t.Fatalf("ListRetentionRules: %v", err)
	}
	if len(rules) != 3 {
		t.Fatalf("seeded presets count = %d, want 3", len(rules))
	}
	for _, r := range rules {
		if r.Enabled {
			t.Fatalf("preset %q must be disabled by default", r.ID)
		}
		if !r.IsPreset {
			t.Fatalf("preset %q must have IsPreset=true", r.ID)
		}
	}

	// Upsert custom rule with higher priority (smaller number).
	custom, err := store.UpsertRetentionRule(ctx, RetentionRule{
		Name:          "Custom 60d bean",
		Enabled:       true,
		Priority:      5,
		OlderThanDays: 60,
		Kinds:         []string{SessionKindConversation},
		SourceTypes:   []string{"offline_bean"},
		ExcludeTags:   []string{ProtectedAudioTag, "vip"},
		Expr:          "duration_min < 15",
	}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("UpsertRetentionRule custom: %v", err)
	}
	if custom.ID == "" || custom.IsPreset {
		t.Fatalf("unexpected custom rule: %+v", custom)
	}

	// Update preset preserves is_preset=true and created_at.
	p0 := rules[0]
	p0.Enabled = true
	p0.OlderThanDays = 120
	updatedPreset, err := store.UpsertRetentionRule(ctx, p0, now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("update preset: %v", err)
	}
	if !updatedPreset.IsPreset || updatedPreset.CreatedAt != p0.CreatedAt || !updatedPreset.Enabled || updatedPreset.OlderThanDays != 120 {
		t.Fatalf("unexpected updated preset: %+v", updatedPreset)
	}

	// Priority ordering puts custom (5) before preset_conversation_90d (10).
	rules, err = store.ListRetentionRules(ctx)
	if err != nil {
		t.Fatalf("ListRetentionRules after upsert: %v", err)
	}
	if len(rules) != 4 || rules[0].ID != custom.ID {
		t.Fatalf("expected custom rule first by priority, got %+v", rules)
	}

	// Delete custom rule and verify EnsureRetentionPresets does not resurrect or reset anything.
	if err := store.DeleteRetentionRule(ctx, custom.ID); err != nil {
		t.Fatalf("DeleteRetentionRule: %v", err)
	}
	if _, err := store.EnsureRetentionPresets(ctx, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("EnsureRetentionPresets second call: %v", err)
	}
	rules, err = store.ListRetentionRules(ctx)
	if err != nil {
		t.Fatalf("ListRetentionRules final: %v", err)
	}
	if len(rules) != 3 || !rules[0].Enabled || rules[0].OlderThanDays != 120 {
		t.Fatalf("presets unexpectedly reset: %+v", rules)
	}
}

func TestPruneSessionIDsAudioWithUnlinkGuardrailsAndSharedFiles(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	oldTS := FormatTimestamp(now.AddDate(0, 0, -100))
	nowStr := FormatTimestamp(now)

	insertSession := func(id, status, tagsJSON, storagePath string, byteSize int64) {
		t.Helper()
		_, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, title, kind, source_type, started_at, ended_at, duration_ms,
				primary_asset_id, status, summary, tags_json, created_at, updated_at
			) VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, 60000, ?, ?, 'important summary', ?, ?, ?)
		`, id, "Title "+id, oldTS, oldTS, "asset-"+id, status, tagsJSON, oldTS, nowStr)
		if err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
		_, err = store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (
				id, session_id, role, source_type, channel_layout,
				started_at, ended_at, duration_ms, sha256, byte_size,
				storage_path, meta_json, created_at
			) VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 60000, ?, ?, ?, '{}', ?)
		`, "asset-"+id, id, oldTS, oldTS, "sha-"+id, byteSize, storagePath, oldTS)
		if err != nil {
			t.Fatalf("insert asset %s: %v", id, err)
		}
		_, err = store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, start_ms, end_ms, text, created_at)
			VALUES (?, ?, 1, 'spk_0', 0, 5000, ?, ?)
		`, id, "asset-"+id, "preserved transcript text for "+id, oldTS)
		if err != nil {
			t.Fatalf("insert segment %s: %v", id, err)
		}
	}

	insertSession("s-ok", "done", `[]`, "archive/2026/09/ok.ogg", 1024)
	insertSession("s-keep", "done", `["KEEP_AUDIO"]`, "archive/2026/09/keep.ogg", 2048)
	insertSession("s-custom-tag", "done", `["legal_hold"]`, "archive/2026/09/legal.ogg", 2048)
	insertSession("s-draft", "done", `[]`, "archive/2026/09/draft.ogg", 2048)
	insertSession("s-processing", "processing", `[]`, "archive/2026/09/proc.ogg", 2048)
	insertSession("s-shared-a", "done", `[]`, "archive/2026/09/shared.ogg", 4096)
	insertSession("s-shared-b", "done", `["keep_audio"]`, "archive/2026/09/shared.ogg", 4096)

	// Add pending_review draft to s-draft.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, created_at)
		VALUES ('d-1', 's-draft', 'update_title', '{"title":"new"}', 'pending_review', ?)
	`, nowStr); err != nil {
		t.Fatalf("insert pending draft: %v", err)
	}

	// Add verified speaker embedding on s-ok to verify it is preserved after audio pruning.
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
		VALUES ('spk-alice', 'Alice', 0, ?, ?)
	`, nowStr, nowStr); err != nil {
		t.Fatalf("insert speaker: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, created_at)
		VALUES ('emb-1', 'spk-alice', 's-ok', 'spk_0', 'offline_bean', 'wespeaker-cnceleb-resnet34-lm-v1', 4, X'0000803F000000000000000000000000', 5000, 0.9, 1, ?)
	`, nowStr); err != nil {
		t.Fatalf("insert speaker_embedding: %v", err)
	}

	unlinked := make(map[string]int)
	res, err := store.PruneSessionIDsAudioWithUnlink(
		ctx,
		[]string{"s-ok", "s-keep", "s-custom-tag", "s-draft", "s-processing", "s-shared-a", "s-shared-b"},
		map[string]RetentionSessionGuard{
			"s-custom-tag": {ExcludedTags: []string{"legal_hold"}},
		},
		now,
		func(storagePath string) (bool, int64, error) {
			unlinked[storagePath]++
			return true, 1024, nil
		},
	)
	if err != nil {
		t.Fatalf("PruneSessionIDsAudioWithUnlink: %v", err)
	}
	// Only s-ok and s-shared-a pass atomic guardrails; only s-ok's file is exclusive and unlinked.
	if res.SessionsPruned != 2 {
		t.Fatalf("SessionsPruned = %d, want 2", res.SessionsPruned)
	}
	if res.FilesDeleted != 1 || unlinked["archive/2026/09/ok.ogg"] != 1 {
		t.Fatalf("unexpected unlinked files: res=%+v unlinked=%v", res, unlinked)
	}
	if unlinked["archive/2026/09/shared.ogg"] != 0 {
		t.Fatal("shared archive file must NOT be unlinked while s-shared-b (keep_audio) still references it")
	}

	// Verify protected sessions stay unpruned.
	for _, protectedID := range []string{"s-keep", "s-custom-tag", "s-draft", "s-processing", "s-shared-b"} {
		flags, err := store.GetSessionQualityFlags(ctx, protectedID)
		if err != nil {
			t.Fatalf("GetSessionQualityFlags(%s): %v", protectedID, err)
		}
		if flags.AudioPruned {
			t.Fatalf("protected session %s must NOT be pruned", protectedID)
		}
	}

	// Verify s-ok is pruned, yet its transcript, summary, and verified voiceprint remain intact.
	okFlags, err := store.GetSessionQualityFlags(ctx, "s-ok")
	if err != nil || !okFlags.AudioPruned {
		t.Fatalf("s-ok audio_pruned = %v (err=%v), want true", okFlags.AudioPruned, err)
	}
	var segCount, embCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments WHERE session_id = 's-ok'`).Scan(&segCount); err != nil || segCount != 1 {
		t.Fatalf("transcript_segments count for s-ok = %d (err=%v), want 1", segCount, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE id = 'emb-1' AND verified = 1`).Scan(&embCount); err != nil || embCount != 1 {
		t.Fatalf("speaker_embeddings count = %d (err=%v), want 1", embCount, err)
	}
}

func TestPruneSessionIDsAudioWithUnlinkSnapshotFingerprintGuard(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	oldTS := FormatTimestamp(now.AddDate(0, 0, -45))
	freshTS := FormatTimestamp(now.Add(-6 * time.Hour))

	seed := func(id, kind, ts string, selfPart int, relPath string) {
		t.Helper()
		_, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, title, kind, source_type, started_at, ended_at, duration_ms,
				primary_asset_id, status, tags_json, stats_json, self_participated, created_at, updated_at
			) VALUES (?, ?, ?, 'offline_bean', ?, ?, 60000, ?, 'done', '[]', '{}', ?, ?, ?)
		`, id, id, kind, ts, ts, "asset-"+id, selfPart, ts, ts)
		if err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
		_, err = store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (
				id, session_id, role, source_type, channel_layout,
				started_at, ended_at, duration_ms, sha256, byte_size,
				storage_path, meta_json, created_at
			) VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 60000, ?, 1024, ?, '{}', ?)
		`, "asset-"+id, id, ts, ts, "sha-"+id, relPath, ts)
		if err != nil {
			t.Fatalf("insert asset %s: %v", id, err)
		}
	}

	seed("s-flipped-self", SessionKindConversation, oldTS, 0, "archive/2026/11/self.ogg")
	seed("s-flipped-kind", SessionKindConversation, oldTS, 0, "archive/2026/11/kind.ogg")
	seed("s-young", SessionKindConversation, freshTS, 0, "archive/2026/12/young.ogg")
	seed("s-unchanged", SessionKindConversation, oldTS, 0, "archive/2026/11/ok.ogg")

	guards := map[string]RetentionSessionGuard{
		"s-flipped-self": {
			HasSnapshot: true, Kind: SessionKindConversation, SourceType: "offline_bean",
			SelfParticipated: false, StartedAt: oldTS, EndedAt: oldTS, DurationMs: 60000, TagsJSON: "[]",
		},
		"s-flipped-kind": {
			HasSnapshot: true, Kind: SessionKindConversation, SourceType: "offline_bean",
			SelfParticipated: false, StartedAt: oldTS, EndedAt: oldTS, DurationMs: 60000, TagsJSON: "[]",
		},
		"s-unchanged": {
			HasSnapshot: true, Kind: SessionKindConversation, SourceType: "offline_bean",
			SelfParticipated: false, StartedAt: oldTS, EndedAt: oldTS, DurationMs: 60000, TagsJSON: "[]",
		},
	}

	// Mutate self_participated WITHOUT touching updated_at, and mutate kind on another session.
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET self_participated = 1 WHERE id = 's-flipped-self'`); err != nil {
		t.Fatalf("flip self_participated: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET kind = 'meeting' WHERE id = 's-flipped-kind'`); err != nil {
		t.Fatalf("flip kind: %v", err)
	}

	var unlinked []string
	res, err := store.PruneSessionIDsAudioWithUnlink(
		ctx,
		[]string{"s-flipped-self", "s-flipped-kind", "s-young", "s-unchanged"},
		guards,
		now,
		func(storagePath string) (bool, int64, error) {
			unlinked = append(unlinked, storagePath)
			return true, 1024, nil
		},
	)
	if err != nil {
		t.Fatalf("PruneSessionIDsAudioWithUnlink: %v", err)
	}
	if res.SessionsPruned != 1 || len(unlinked) != 1 || unlinked[0] != "archive/2026/11/ok.ogg" {
		t.Fatalf("expected only s-unchanged pruned, got res=%+v unlinked=%v", res, unlinked)
	}
}
