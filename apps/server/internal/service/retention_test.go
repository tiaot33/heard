package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
)

func TestCompileRetentionExprValidationAndSandbox(t *testing.T) {
	validExprs := []string{
		"",
		`age_days >= 30 && kind == "conversation"`,
		`source_type in ["offline_bean", "phone_memo"] && duration_min < 15.5`,
		`!self_participated && self_talk_sec < 5 && audio_size_mb > 1.2`,
		`!("vip" in tags) && len(tags) < 3 && !has_pending_drafts`,
		`any(tags, lower(#) == "temp") || hasPrefix(source_type, "desktop_")`,
	}
	for _, src := range validExprs {
		if _, err := CompileRetentionExpr(src); err != nil {
			t.Errorf("CompileRetentionExpr(%q) unexpected error: %v", src, err)
		}
	}

	invalidExprs := []struct {
		name string
		expr string
	}{
		{"syntax error", `age_days >= &&`},
		{"non-bool int", `age_days + 1`},
		{"non-bool string", `kind`},
		{"non-bool slice", `tags`},
		{"unknown variable", `secret_field == "x"`},
		{"disallowed builtin repeat", `len(repeat("a", 100000)) > 1`},
		{"disallowed builtin fromJSON", `fromJSON("{}") != nil`},
		{"disallowed builtin toJSON", `len(toJSON(tags)) > 0`},
		{"disallowed builtin now", `now() != nil`},
		{"disallowed builtin type", `type(kind) == "string"`},
		{"disallowed builtin get", `get(tags, 0) == "a"`},
		{"exceeds max length", strings.Repeat("true && ", 200) + "true"},
	}
	for _, tc := range invalidExprs {
		if _, err := CompileRetentionExpr(tc.expr); err == nil {
			t.Errorf("CompileRetentionExpr(%s: %q) expected error, got nil", tc.name, tc.expr)
		}
	}
}

func TestValidateRetentionCronExpr(t *testing.T) {
	for _, valid := range []string{"0 3 * * *", "30 2 * * 0", "*/15 4 * * 1-5", "0   0   1   *   *"} {
		if _, _, err := ValidateRetentionCronExpr(valid); err != nil {
			t.Errorf("ValidateRetentionCronExpr(%q) unexpected error: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"",
		"0 3 * *",
		"0 0 3 * * *",
		"@daily",
		"@every 1m",
		"CRON_TZ=UTC 0 3 * * *",
		"TZ=Asia/Shanghai 0 3 * * *",
		"99 3 * * *",
	} {
		if _, _, err := ValidateRetentionCronExpr(invalid); err == nil {
			t.Errorf("ValidateRetentionCronExpr(%q) expected error, got nil", invalid)
		}
	}
}

func TestRetentionGuardrailsDryRunAndRealPrunePreservesMemory(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	archiveDir := filepath.Join(tmpDir, "archive")
	store, err := db.Open(ctx, filepath.Join(tmpDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	svc, err := New(store, nil, WithLocation(loc), WithStorageOps(StorageOpsConfig{ArchiveDir: archiveDir}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	writeAudio := func(relPath string, size int) string {
		t.Helper()
		full := filepath.Join(archiveDir, strings.TrimPrefix(relPath, "archive/"))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, make([]byte, size), 0o600); err != nil {
			t.Fatalf("write audio: %v", err)
		}
		return full
	}

	seedSession := func(id, title, kind, sourceType, status string, ageDays float64, selfPart bool, selfTalkMs int64, tagsJSON, relPath string, byteSize int) {
		t.Helper()
		ts := db.FormatTimestamp(now.Add(-time.Duration(ageDays * float64(24*time.Hour))))
		nowStr := db.FormatTimestamp(now)
		spInt := 0
		if selfPart {
			spInt = 1
		}
		statsJSON := `{}`
		if selfTalkMs > 0 {
			statsJSON = `{"self_talk_ms":` + strings.TrimSpace(time.Duration(selfTalkMs).String()[:0]) + `}`
		}
		_ = statsJSON
		statsRaw := `{"self_talk_ms":0}`
		if selfTalkMs > 0 {
			statsRaw = `{"self_talk_ms":` + formatInt64(selfTalkMs) + `}`
		}
		_, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, title, kind, source_type, started_at, ended_at, duration_ms,
				primary_asset_id, status, summary, tags_json, stats_json, self_participated,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 180000, ?, ?, ?, ?, ?, ?, ?, ?)
		`, id, title, kind, sourceType, ts, ts, "asset-"+id, status, "Summary for "+title, tagsJSON, statsRaw, spInt, ts, nowStr)
		if err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
		_, err = store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (
				id, session_id, role, source_type, channel_layout,
				started_at, ended_at, duration_ms, sha256, byte_size,
				storage_path, meta_json, created_at
			) VALUES (?, ?, 'primary', ?, 'mono_mixed', ?, ?, 180000, ?, ?, ?, '{}', ?)
		`, "asset-"+id, id, sourceType, ts, ts, "sha-"+id, byteSize, relPath, ts)
		if err != nil {
			t.Fatalf("insert asset %s: %v", id, err)
		}
		_, err = store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, start_ms, end_ms, text, created_at)
			VALUES (?, ?, 1, 'spk_0', 0, 5000, ?, ?)
		`, id, "asset-"+id, "关键词保留记忆内容 "+title, ts)
		if err != nil {
			t.Fatalf("insert transcript %s: %v", id, err)
		}
	}

	// 1. Eligible 45-day unparticipated conversation (matches 30d unparticipated preset).
	pUnpart := writeAudio("archive/2026/11/unpart.ogg", 4096)
	seedSession("s-unpart", "Unparticipated Chat", db.SessionKindConversation, "offline_bean", "done", 45, false, 0, `[]`, "archive/2026/11/unpart.ogg", 4096)

	// 2. 45-day participated conversation (must NOT match 30d unparticipated preset).
	pPart := writeAudio("archive/2026/11/part.ogg", 4096)
	seedSession("s-part", "Participated Chat", db.SessionKindConversation, "offline_bean", "done", 45, true, 30000, `[]`, "archive/2026/11/part.ogg", 4096)

	// 3. 100-day unparticipated conversation tagged keep_audio (hard guardrail!).
	pKeep := writeAudio("archive/2026/09/keep.ogg", 8192)
	seedSession("s-keep", "Keep Audio Chat", db.SessionKindConversation, "offline_bean", "done", 100, false, 0, `["keep_audio"]`, "archive/2026/09/keep.ogg", 8192)

	// 4. 100-day unparticipated conversation with pending_review draft (hard guardrail!).
	pDraft := writeAudio("archive/2026/09/draft.ogg", 8192)
	seedSession("s-draft", "Pending Draft Chat", db.SessionKindConversation, "offline_bean", "done", 100, false, 0, `[]`, "archive/2026/09/draft.ogg", 8192)
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, status, created_at)
		VALUES ('draft-1', 's-draft', 'update_title', '{"title":"X"}', 'pending_review', ?)
	`, db.FormatTimestamp(now)); err != nil {
		t.Fatalf("insert pending draft: %v", err)
	}

	// 5. 100-day processing session (hard guardrail!).
	pProc := writeAudio("archive/2026/09/proc.ogg", 8192)
	seedSession("s-proc", "Still Processing", db.SessionKindConversation, "offline_bean", "processing", 100, false, 0, `[]`, "archive/2026/09/proc.ogg", 8192)

	// 6. 0.5-day fresh recording (hard guardrail: < 1 day!).
	pFresh := writeAudio("archive/2026/12/fresh.ogg", 8192)
	seedSession("s-fresh", "Today Recording", db.SessionKindConversation, "offline_bean", "done", 0.5, false, 0, `[]`, "archive/2026/12/fresh.ogg", 8192)

	// Guardrail: reject older_than_days < 1 on save and dry-run!
	if _, err := svc.UpdateRetention(ctx, UpdateRetentionRequest{
		Rule: &RetentionRuleInput{
			Name:          "Aggressive zero day",
			Enabled:       true,
			OlderThanDays: 0,
		},
	}); err == nil {
		t.Fatal("expected error rejecting older_than_days=0 on save")
	}
	if _, err := svc.DryRunRetention(ctx, archiveDir, RetentionDryRunRequest{
		Rule: &RetentionRuleInput{
			Name:          "Aggressive zero day",
			Enabled:       true,
			OlderThanDays: 0,
			Expr:          "true",
		},
	}); err == nil {
		t.Fatal("expected error rejecting older_than_days=0 on dry-run")
	}

	// Even with expr="true" and older_than_days=1 and empty exclude_tags, guardrails still protect keep/draft/proc/fresh!
	drAll, err := svc.DryRunRetention(ctx, archiveDir, RetentionDryRunRequest{
		Rule: &RetentionRuleInput{
			Name:          "Wildcard test",
			Enabled:       true,
			OlderThanDays: 1,
			ExcludeTags:   []string{}, // omits keep_audio intentionally
			Expr:          "true",
		},
	})
	if err != nil {
		t.Fatalf("DryRunRetention wildcard: %v", err)
	}
	if drAll.MatchedSessions != 2 {
		t.Fatalf("wildcard matched_sessions = %d, want 2 (only s-unpart and s-part), got samples=%+v", drAll.MatchedSessions, drAll.Samples)
	}
	if drAll.SkippedGuardrails.NotDone != 1 || drAll.SkippedGuardrails.PendingDrafts != 1 ||
		drAll.SkippedGuardrails.ProtectedTag != 1 || drAll.SkippedGuardrails.YoungerThanMinAge != 1 {
		t.Fatalf("unexpected skipped guardrails: %+v", drAll.SkippedGuardrails)
	}
	// Dry-Run MUST NOT delete any disk file!
	for _, p := range []string{pUnpart, pPart, pKeep, pDraft, pProc, pFresh} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("Dry-Run must never delete %s: %v", p, err)
		}
	}

	// Enable the built-in 30d unparticipated preset and verify Dry-Run & real Run.
	state, err := svc.GetRetentionState(ctx)
	if err != nil {
		t.Fatalf("GetRetentionState: %v", err)
	}
	var unpartPreset db.RetentionRule
	for _, r := range state.Rules {
		if r.ID == db.PresetRuleUnparticipated30d {
			unpartPreset = r
			break
		}
	}
	if unpartPreset.ID == "" {
		t.Fatal("missing built-in preset_unparticipated_30d")
	}
	pri := unpartPreset.Priority
	if _, err := svc.UpdateRetention(ctx, UpdateRetentionRequest{
		Rule: &RetentionRuleInput{
			ID:                      unpartPreset.ID,
			Name:                    unpartPreset.Name,
			Enabled:                 true,
			Priority:                &pri,
			OlderThanDays:           unpartPreset.OlderThanDays,
			Kinds:                   unpartPreset.Kinds,
			SourceTypes:             unpartPreset.SourceTypes,
			OnlySelfNotParticipated: true,
			ExcludeTags:             unpartPreset.ExcludeTags,
		},
	}); err != nil {
		t.Fatalf("enable unpart preset: %v", err)
	}

	drPreset, err := svc.DryRunRetention(ctx, archiveDir, RetentionDryRunRequest{})
	if err != nil {
		t.Fatalf("DryRunRetention enabled presets: %v", err)
	}
	if drPreset.MatchedSessions != 1 || drPreset.EstimatedFilesDeleted != 1 || drPreset.EstimatedBytesFreed != 4096 {
		t.Fatalf("unexpected preset dry-run: %+v", drPreset)
	}
	if drPreset.Samples[0].SessionID != "s-unpart" {
		t.Fatalf("expected s-unpart sample, got %+v", drPreset.Samples[0])
	}

	// Execute real cleanup.
	runRes, err := svc.RunRetention(ctx, archiveDir, "manual")
	if err != nil {
		t.Fatalf("RunRetention: %v", err)
	}
	if runRes.SessionsPruned != 1 || runRes.FilesDeleted != 1 || runRes.BytesFreed != 4096 {
		t.Fatalf("unexpected RunRetention result: %+v", runRes)
	}
	if runRes.Config.LastRunSessions != 1 || runRes.Config.LastRunBytesFreed != 4096 || runRes.Config.LastRunTrigger != "manual" {
		t.Fatalf("unexpected persisted last_run summary: %+v", runRes.Config)
	}

	// Disk check: s-unpart deleted, all others untouched!
	if _, err := os.Stat(pUnpart); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected %s to be deleted, stat err=%v", pUnpart, err)
	}
	for _, p := range []string{pPart, pKeep, pDraft, pProc, pFresh} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected %s to remain on disk: %v", p, err)
		}
	}

	// Text memory & FTS search MUST remain 100% intact for s-unpart!
	ov, err := svc.GetSessionOverview(ctx, "s-unpart")
	if err != nil {
		t.Fatalf("GetSessionOverview(s-unpart): %v", err)
	}
	if !ov.AudioPruned || ov.Summary != "Summary for Unparticipated Chat" {
		t.Fatalf("expected pruned overview with intact summary, got %+v", ov)
	}
	sr, err := svc.SearchMemories(ctx, SearchMemoriesInput{Query: "Unparticipated Chat"})
	if err != nil {
		t.Fatalf("SearchMemories after prune: %v", err)
	}
	found := false
	for _, hit := range sr.Results {
		if hit.SessionID == "s-unpart" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected pruned session s-unpart to remain searchable, hits=%+v", sr.Results)
	}

	// Second RunRetention must be idempotent (already pruned session skipped).
	runRes2, err := svc.RunRetention(ctx, archiveDir, "manual")
	if err != nil {
		t.Fatalf("second RunRetention: %v", err)
	}
	if runRes2.MatchedSessions != 0 || runRes2.SessionsPruned != 0 {
		t.Fatalf("second RunRetention should be idempotent, got %+v", runRes2)
	}
}

func TestRetentionSchedulerHotReloadTimezoneAndReentrancy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	svc, err := New(store, nil, WithLocation(shanghai))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	sched := NewRetentionScheduler(svc, filepath.Join(tmpDir, "archive"), nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		sched.Run(ctx)
	}()

	// Wait until scheduler has started.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sched.Snapshot().Started {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sched.Snapshot().Started {
		t.Fatal("retention scheduler failed to start")
	}
	if sched.Snapshot().Enabled {
		t.Fatal("retention scheduler should start disabled")
	}

	// Hot-reload: enable with "15 4 * * *" in Asia/Shanghai.
	en := true
	cron1 := "15 4 * * *"
	st, err := svc.UpdateRetention(ctx, UpdateRetentionRequest{
		Enabled:  &en,
		CronExpr: &cron1,
	})
	if err != nil {
		t.Fatalf("UpdateRetention enable: %v", err)
	}
	if !st.Config.Enabled || st.Config.Timezone != "Asia/Shanghai" || st.Config.NextRunAt == "" {
		t.Fatalf("unexpected enabled config view: %+v", st.Config)
	}
	snap1 := sched.Snapshot()
	if !snap1.Enabled || snap1.CronExpr != "15 4 * * *" || snap1.NextRunAt.IsZero() {
		t.Fatalf("scheduler did not hot-reload on enable: %+v", snap1)
	}
	if snap1.NextRunAt.In(shanghai).Hour() != 4 || snap1.NextRunAt.In(shanghai).Minute() != 15 {
		t.Fatalf("expected next run at 04:15 Asia/Shanghai, got %v", snap1.NextRunAt.In(shanghai))
	}

	// Hot-reload again to "45 5 * * *".
	cron2 := "45 5 * * *"
	if _, err := svc.UpdateRetention(ctx, UpdateRetentionRequest{CronExpr: &cron2}); err != nil {
		t.Fatalf("UpdateRetention cron2: %v", err)
	}
	snap2 := sched.Snapshot()
	if snap2.CronExpr != "45 5 * * *" || snap2.NextRunAt.In(shanghai).Hour() != 5 || snap2.NextRunAt.In(shanghai).Minute() != 45 {
		t.Fatalf("scheduler did not hot-reload cron2: %+v", snap2)
	}

	// Hot-reload disable.
	dis := false
	if _, err := svc.UpdateRetention(ctx, UpdateRetentionRequest{Enabled: &dis}); err != nil {
		t.Fatalf("UpdateRetention disable: %v", err)
	}
	snap3 := sched.Snapshot()
	if snap3.Enabled || !snap3.NextRunAt.IsZero() {
		t.Fatalf("scheduler did not hot-reload disable: %+v", snap3)
	}

	// Re-entrancy guard: lock retentionRunMu to simulate in-flight run, concurrent RunRetention must return ErrConflict.
	svc.retentionRunMu.Lock()
	var wg sync.WaitGroup
	var concurrentErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, concurrentErr = svc.RunRetention(ctx, "", "manual")
	}()
	wg.Wait()
	svc.retentionRunMu.Unlock()
	if !errors.Is(concurrentErr, ErrConflict) {
		t.Fatalf("expected ErrConflict on re-entrant RunRetention, got %v", concurrentErr)
	}

	// Graceful shutdown.
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("retention scheduler did not shut down gracefully")
	}
}

func TestRetentionExprDivisionByZeroFailSafeAndShortCircuit(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	archiveDir := filepath.Join(tmpDir, "archive")
	store, err := db.Open(ctx, filepath.Join(tmpDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	svc, err := New(store, nil, WithStorageOps(StorageOpsConfig{ArchiveDir: archiveDir}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	// Type-checking still rejects non-numeric division, unknown variables, disallowed builtins,
	// and direct __safe_div calls inside division operands at compile time.
	for _, badDivExpr := range []string{
		`"a" / "b" > 0`,
		`duration_min / self_talk_secs > 2`,
		`unknown_var / 2 > 0`,
		`fromJSON("{}") / 1 > 0`,
		`__safe_div(1, 2) > 0`,
		`__safe_div(fromJSON("{}"), 1) > 0`,
	} {
		if _, err := CompileRetentionExpr(badDivExpr); err == nil {
			t.Fatalf("expected compile error for %q, got nil", badDivExpr)
		}
	}

	writeAudio := func(relPath string) string {
		t.Helper()
		full := filepath.Join(archiveDir, strings.TrimPrefix(relPath, "archive/"))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, make([]byte, 1024), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		return full
	}
	seed := func(id string, durMs, selfTalkMs int64, relPath string) {
		t.Helper()
		ts := db.FormatTimestamp(now.AddDate(0, 0, -40))
		statsRaw := `{"self_talk_ms":` + formatInt64(selfTalkMs) + `}`
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (
				id, title, kind, source_type, started_at, ended_at, duration_ms,
				primary_asset_id, status, tags_json, stats_json, self_participated, created_at, updated_at
			) VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, ?, ?, 'done', '[]', ?, 0, ?, ?)
		`, id, id, ts, ts, durMs, "asset-"+id, statsRaw, ts, ts); err != nil {
			t.Fatalf("insert session %s: %v", id, err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (
				id, session_id, role, source_type, channel_layout,
				started_at, ended_at, duration_ms, sha256, byte_size,
				storage_path, meta_json, created_at
			) VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, ?, ?, 1024, ?, '{}', ?)
		`, "asset-"+id, id, ts, ts, durMs, "sha-"+id, relPath, ts); err != nil {
			t.Fatalf("insert asset %s: %v", id, err)
		}
	}

	pZero := writeAudio("archive/2026/11/zero-self.ogg")
	seed("s-zero-self", 30*60*1000, 0, "archive/2026/11/zero-self.ogg") // duration_min=30, self_talk_sec=0
	pRatio := writeAudio("archive/2026/11/high-ratio.ogg")
	seed("s-high-ratio", 30*60*1000, 10*1000, "archive/2026/11/high-ratio.ogg") // duration_min=30, self_talk_sec=10 -> ratio=3 > 2

	// 1. Direct division by zero (duration_min / self_talk_sec > 2): must NOT match s-zero-self (+Inf blocked), MUST match s-high-ratio.
	dr, err := svc.DryRunRetention(ctx, archiveDir, RetentionDryRunRequest{
		Rule: &RetentionRuleInput{
			Name:          "Ratio rule",
			Enabled:       true,
			OlderThanDays: 30,
			Expr:          `duration_min / self_talk_sec > 2`,
		},
	})
	if err != nil {
		t.Fatalf("DryRun ratio rule: %v", err)
	}
	if dr.MatchedSessions != 1 || dr.Samples[0].SessionID != "s-high-ratio" {
		t.Fatalf("division by zero must fail-safe to false; got matched=%d samples=%+v", dr.MatchedSessions, dr.Samples)
	}

	// 2. Negated division by zero: !(duration_min / self_talk_sec > 2) must STILL fail-safe to false on s-zero-self!
	drNeg, err := svc.DryRunRetention(ctx, archiveDir, RetentionDryRunRequest{
		Rule: &RetentionRuleInput{
			Name:          "Negated ratio rule",
			Enabled:       true,
			OlderThanDays: 30,
			Expr:          `!(duration_min / self_talk_sec > 2)`,
		},
	})
	if err != nil {
		t.Fatalf("DryRun negated ratio rule: %v", err)
	}
	if drNeg.MatchedSessions != 0 {
		t.Fatalf("negated division by zero must fail-safe to false; got samples=%+v", drNeg.Samples)
	}

	// 3. Constant division by zero (1 / 0 > 0 and 1.0 / 0.0 > 0) must never fold to +Inf > 0 == true,
	//    and constant integer modulo by zero is rejected at compile time while dynamic % 0 fails safe.
	if _, err := CompileRetentionExpr(`1 % 0 == 0`); err == nil {
		t.Fatal("expected compile error for constant integer modulo by zero")
	}
	for _, constExpr := range []string{`1 / 0 > 0`, `1.0 / 0.0 > 0`, `int(duration_min) % int(self_talk_sec) == 0`} {
		drConst, err := svc.DryRunRetention(ctx, archiveDir, RetentionDryRunRequest{
			Rule: &RetentionRuleInput{
				Name:          "Zero div/mod",
				Enabled:       true,
				OlderThanDays: 30,
				Expr:          constExpr,
			},
		})
		if err != nil {
			t.Fatalf("DryRun expr %q: %v", constExpr, err)
		}
		if constExpr != `int(duration_min) % int(self_talk_sec) == 0` && drConst.MatchedSessions != 0 {
			t.Fatalf("const expr %q must fail-safe to 0 matches, got %d", constExpr, drConst.MatchedSessions)
		}
		if constExpr == `int(duration_min) % int(self_talk_sec) == 0` {
			for _, sm := range drConst.Samples {
				if sm.SessionID == "s-zero-self" {
					t.Fatalf("dynamic modulo by zero must fail-safe to false on s-zero-self")
				}
			}
		}
	}

	// 4. Short-circuit guard works cleanly and real Run deletes ONLY s-high-ratio, preserving s-zero-self.
	if _, err := svc.UpdateRetention(ctx, UpdateRetentionRequest{
		Rule: &RetentionRuleInput{
			Name:          "Short-circuit ratio",
			Enabled:       true,
			OlderThanDays: 30,
			Expr:          `self_talk_sec > 0 && duration_min / self_talk_sec > 2`,
		},
	}); err != nil {
		t.Fatalf("save short-circuit rule: %v", err)
	}
	runRes, err := svc.RunRetention(ctx, archiveDir, "manual")
	if err != nil {
		t.Fatalf("RunRetention short-circuit: %v", err)
	}
	if runRes.SessionsPruned != 1 || runRes.FilesDeleted != 1 {
		t.Fatalf("expected 1 pruned session, got %+v", runRes)
	}
	if _, err := os.Stat(pZero); err != nil {
		t.Fatalf("s-zero-self audio must be preserved: %v", err)
	}
	if _, err := os.Stat(pRatio); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("s-high-ratio audio must be deleted, err=%v", err)
	}
}

func TestRetentionSkipsSessionMarkedSelfParticipatedConcurrently(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	archiveDir := filepath.Join(tmpDir, "archive")
	store, err := db.Open(ctx, filepath.Join(tmpDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	svc, err := New(store, nil, WithStorageOps(StorageOpsConfig{ArchiveDir: archiveDir}))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}
	svc.now = func() time.Time { return now }

	relPath := "archive/2026/11/race-self.ogg"
	fullPath := filepath.Join(archiveDir, "2026/11/race-self.ogg")
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fullPath, make([]byte, 2048), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}

	oldTS := db.FormatTimestamp(now.AddDate(0, 0, -45))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms,
			primary_asset_id, status, tags_json, stats_json, self_participated, created_at, updated_at
		) VALUES ('s-race', 'Race Session', 'conversation', 'offline_bean', ?, ?, 120000, 'a-race', 'done', '[]', '{}', 0, ?, ?)
	`, oldTS, oldTS, oldTS, oldTS); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, role, source_type, channel_layout,
			started_at, ended_at, duration_ms, sha256, byte_size,
			storage_path, meta_json, created_at
		) VALUES ('a-race', 's-race', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 120000, 'sha-race', 2048, ?, '{}', ?)
	`, oldTS, oldTS, relPath, oldTS); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO session_speakers (session_id, speaker_label, talk_duration_ms, turn_count, talk_ratio, updated_at)
		VALUES ('s-race', 'spk_0', 30000, 3, 0.5, ?)
	`, oldTS); err != nil {
		t.Fatalf("insert session_speaker: %v", err)
	}

	// Step 1: Evaluate rules while self_participated = 0 (matches only_self_not_participated rule).
	compiled, err := compileRulesForEvaluation([]db.RetentionRule{{
		ID:                      "r-unpart",
		Name:                    "30d unpart",
		Enabled:                 true,
		Priority:                10,
		OlderThanDays:           30,
		OnlySelfNotParticipated: true,
		ExcludeTags:             []string{db.ProtectedAudioTag},
	}}, false)
	if err != nil {
		t.Fatalf("compileRulesForEvaluation: %v", err)
	}
	eval, err := svc.evaluateRetentionRules(ctx, compiled, archiveDir, 10)
	if err != nil {
		t.Fatalf("evaluateRetentionRules: %v", err)
	}
	if len(eval.matchedSessionIDs) != 1 || eval.matchedSessionIDs[0] != "s-race" {
		t.Fatalf("expected s-race matched initially, got %v", eval.matchedSessionIDs)
	}

	// Step 2: Concurrently before final write tx, owner marks spk_0 as [我] (updates self_participated=1 without changing sessions.updated_at).
	if _, err := svc.AssignSessionSpeaker(ctx, "s-race", "spk_0", AssignSpeakerInput{MarkSelf: true}); err != nil {
		t.Fatalf("AssignSessionSpeaker(MarkSelf: true): %v", err)
	}

	// Step 3: Final write tx must detect the self_participated change and skip pruning!
	pruneRes, err := store.PruneSessionIDsAudioWithUnlink(
		ctx,
		eval.matchedSessionIDs,
		eval.guardsBySession,
		now,
		func(storagePath string) (bool, int64, error) {
			return removeConfinedArchiveFileWithSize(archiveDir, storagePath)
		},
	)
	if err != nil {
		t.Fatalf("PruneSessionIDsAudioWithUnlink: %v", err)
	}
	if pruneRes.SessionsPruned != 0 || pruneRes.FilesDeleted != 0 {
		t.Fatalf("expected concurrent MarkSelf session to be skipped, got %+v", pruneRes)
	}
	if _, err := os.Stat(fullPath); err != nil {
		t.Fatalf("audio file must remain on disk after MarkSelf race: %v", err)
	}
	flags, err := store.GetSessionQualityFlags(ctx, "s-race")
	if err != nil || flags.AudioPruned {
		t.Fatalf("session must stay audio_pruned=false, got %+v err=%v", flags, err)
	}
}

func formatInt64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
