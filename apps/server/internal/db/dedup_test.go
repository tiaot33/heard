package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func seedSessionForDedupTest(
	t *testing.T,
	store *Store,
	sessID, assetID, jobID, layout, kind string,
	startedAt, endedAt time.Time,
	tsTrusted bool,
	segs []TranscriptSegment,
) (leaseToken string) {
	t.Helper()
	ctx := t.Context()
	now := FormatTimestamp(startedAt)
	durMs := endedAt.Sub(startedAt).Milliseconds()
	tsInt := 0
	if tsTrusted {
		tsInt = 1
	}
	srcType := "offline_bean"
	if layout == "dual_me_remote" {
		srcType = "desktop_macos"
	}

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (
			id, title, kind, source_type, started_at, ended_at, duration_ms,
			primary_asset_id, status, timestamp_trusted, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?)
	`, sessID, sessID, kind, srcType, FormatTimestamp(startedAt), FormatTimestamp(endedAt), durMs, assetID, tsInt, now, now); err != nil {
		t.Fatalf("seed session %s: %v", sessID, err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, role, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, asr_done, correction_done, created_at
		) VALUES (?, ?, 'primary', ?, ?, 'wav', ?, ?, ?, ?, 1024, 'archive/2026/12/x.wav', '{}', 1, 1, ?)
	`, assetID, sessID, srcType, layout, FormatTimestamp(startedAt), FormatTimestamp(endedAt), durMs, "sha-"+assetID, now); err != nil {
		t.Fatalf("seed asset %s: %v", assetID, err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
		VALUES (?, ?, ?, NULL, 'transcribe', 'processing', 'summarizing', 1, 3, ?, ?, ?, ?)
	`, jobID, sessID, assetID, FormatTimestamp(startedAt.Add(10*time.Minute)), "lease-"+jobID, now, now); err != nil {
		t.Fatalf("seed job %s: %v", jobID, err)
	}
	for i, seg := range segs {
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, confidence, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0.95, ?)
		`, sessID, assetID, i, seg.SpeakerLabel, seg.Channel, seg.StartMs, seg.EndMs, seg.Text, seg.CorrectedText, now); err != nil {
			t.Fatalf("seed segment %d for %s: %v", i, sessID, err)
		}
	}
	return "lease-" + jobID
}

func TestCompletePipelineJobBidirectionalDedupConvergenceAndDeleteUnbind(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

	dualSegs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 15_000, Text: "我们今天讨论文本锚点去重方案的数据库收敛逻辑。"},
		{SpeakerLabel: "spk_0", Channel: "right", StartMs: 18_000, EndMs: 30_000, Text: "同意，无论电脑端还是录音豆先完成转写，最终状态都必须完全一致。"},
	}
	beanSegs := []TranscriptSegment{
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 5_000, EndMs: 15_000, Text: "我们今天讨论文本锚点去重方案的数据库收敛逻辑。"},
		{SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 18_000, EndMs: 30_000, Text: "同意，无论电脑端还是录音豆先完成转写，最终状态都必须完全一致。"},
	}

	for _, dualFirst := range []bool{true, false} {
		name := "bean_first"
		if dualFirst {
			name = "dual_first"
		}
		t.Run(name, func(t *testing.T) {
			store, err := Open(ctx, filepath.Join(t.TempDir(), name+".db"))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer store.Close()

			dualLease := seedSessionForDedupTest(t, store, "dual-1", "a-dual", "j-dual", "dual_me_remote", SessionKindMeeting,
				base, base.Add(10*time.Minute), true, dualSegs)
			beanLease := seedSessionForDedupTest(t, store, "bean-1", "a-bean", "j-bean", "mono_mixed", SessionKindConversation,
				base.Add(2*time.Minute), base.Add(12*time.Minute), true, beanSegs)

			completeDual := func() {
				if err := store.CompletePipelineJob(ctx, PipelineCompletion{
					JobID:      "j-dual",
					LeaseToken: dualLease,
					SessionID:  "dual-1",
					StatsJSON:  "{}",
					Now:        base.Add(1 * time.Minute),
				}); err != nil {
					t.Fatalf("complete dual: %v", err)
				}
			}
			completeBean := func() {
				if err := store.CompletePipelineJob(ctx, PipelineCompletion{
					JobID:      "j-bean",
					LeaseToken: beanLease,
					SessionID:  "bean-1",
					StatsJSON:  "{}",
					Now:        base.Add(1 * time.Minute),
				}); err != nil {
					t.Fatalf("complete bean: %v", err)
				}
			}

			if dualFirst {
				completeDual()
				completeBean()
			} else {
				completeBean()
				completeDual()
			}

			dualSess, err := store.GetSession(ctx, "dual-1")
			if err != nil {
				t.Fatalf("GetSession dual: %v", err)
			}
			beanSess, err := store.GetSession(ctx, "bean-1")
			if err != nil {
				t.Fatalf("GetSession bean: %v", err)
			}
			if dualSess.DuplicateOfSessionID != "" {
				t.Fatalf("dual should not be folded, got duplicate_of=%q", dualSess.DuplicateOfSessionID)
			}
			if beanSess.DuplicateOfSessionID != "dual-1" {
				t.Fatalf("bean duplicate_of_session_id = %q, want dual-1", beanSess.DuplicateOfSessionID)
			}

			var metaVerBefore int64
			_ = store.Reader().QueryRowContext(ctx, `SELECT meta_version FROM search_index_state WHERE id = 1`).Scan(&metaVerBefore)

			if _, err := store.DeleteSession(ctx, "dual-1"); err != nil {
				t.Fatalf("DeleteSession dual-1: %v", err)
			}

			beanAfterDel, err := store.GetSession(ctx, "bean-1")
			if err != nil {
				t.Fatalf("GetSession bean after delete: %v", err)
			}
			if beanAfterDel.DuplicateOfSessionID != "" {
				t.Fatalf("bean duplicate_of_session_id after primary delete = %q, want empty", beanAfterDel.DuplicateOfSessionID)
			}
			var metaVerAfter int64
			_ = store.Reader().QueryRowContext(ctx, `SELECT meta_version FROM search_index_state WHERE id = 1`).Scan(&metaVerAfter)
			if metaVerAfter <= metaVerBefore {
				t.Fatalf("expected meta_version to advance on delete/unbind: before=%d after=%d", metaVerBefore, metaVerAfter)
			}
		})
	}
}

func TestCompletePipelineJobConcurrentFinalizeRaceConvergence(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 13, 11, 0, 0, 0, time.UTC)

	dualSegs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 2_000, EndMs: 12_000, Text: "并发提交测试验证双端同时收尾时不会遗漏重复折叠。"},
		{SpeakerLabel: "spk_0", Channel: "right", StartMs: 14_000, EndMs: 24_000, Text: "是的，事务内串行写锁保证最后提交者一定能看到先提交者。"},
	}
	beanSegs := []TranscriptSegment{
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2_000, EndMs: 12_000, Text: "并发提交测试验证双端同时收尾时不会遗漏重复折叠。"},
		{SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 14_000, EndMs: 24_000, Text: "是的，事务内串行写锁保证最后提交者一定能看到先提交者。"},
	}

	for range 8 {
		store, err := Open(ctx, filepath.Join(t.TempDir(), "race.db"))
		if err != nil {
			t.Fatalf("Open: %v", err)
		}

		dualLease := seedSessionForDedupTest(t, store, "dual-r", "a-dual-r", "j-dual-r", "dual_me_remote", SessionKindMeeting,
			base, base.Add(10*time.Minute), true, dualSegs)
		beanLease := seedSessionForDedupTest(t, store, "bean-r", "a-bean-r", "j-bean-r", "mono_mixed", SessionKindConversation,
			base.Add(-90*time.Second), base.Add(8*time.Minute+30*time.Second), true, beanSegs)

		start := make(chan struct{})
		var (
			wg      sync.WaitGroup
			errDual error
			errBean error
		)
		wg.Go(func() {
			<-start
			errDual = store.CompletePipelineJob(ctx, PipelineCompletion{
				JobID: "j-dual-r", LeaseToken: dualLease, SessionID: "dual-r", StatsJSON: "{}", Now: base.Add(time.Minute),
			})
		})
		wg.Go(func() {
			<-start
			errBean = store.CompletePipelineJob(ctx, PipelineCompletion{
				JobID: "j-bean-r", LeaseToken: beanLease, SessionID: "bean-r", StatsJSON: "{}", Now: base.Add(time.Minute),
			})
		})
		close(start)
		wg.Wait()

		if errDual != nil || errBean != nil {
			_ = store.Close()
			t.Fatalf("concurrent finalize errors: dual=%v bean=%v", errDual, errBean)
		}
		beanSess, err := store.GetSession(ctx, "bean-r")
		_ = store.Close()
		if err != nil || beanSess.DuplicateOfSessionID != "dual-r" {
			t.Fatalf("concurrent race missed dedup convergence: sess=%+v err=%v", beanSess, err)
		}
	}
}

func TestCompletePipelineJobRespectsUntrustedTimestampNoiseAndDismissed(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "guards.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	sharedSegs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 15_000, Text: "这是一段用来验证时间戳不可信和已取消折叠保护的会议内容。"},
		{SpeakerLabel: "spk_0", Channel: "right", StartMs: 18_000, EndMs: 28_000, Text: "所有保护标记生效时系统绝不应再次自动折叠该会话。"},
	}

	dualLease := seedSessionForDedupTest(t, store, "dual-g", "a-dg", "j-dg", "dual_me_remote", SessionKindMeeting,
		base, base.Add(10*time.Minute), true, sharedSegs)
	untrustedLease := seedSessionForDedupTest(t, store, "bean-untrusted", "a-bu", "j-bu", "mono_mixed", SessionKindConversation,
		base, base.Add(10*time.Minute), false, sharedSegs)
	noiseLease := seedSessionForDedupTest(t, store, "bean-noise", "a-bn", "j-bn", "mono_mixed", SessionKindMediaOrNoise,
		base, base.Add(10*time.Minute), true, sharedSegs)
	dismissedLease := seedSessionForDedupTest(t, store, "bean-dismissed", "a-bd", "j-bd", "mono_mixed", SessionKindConversation,
		base, base.Add(10*time.Minute), true, sharedSegs)

	if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET dedup_dismissed = 1 WHERE id = 'bean-dismissed'`); err != nil {
		t.Fatalf("set dedup_dismissed: %v", err)
	}

	complete := func(jobID, lease, sessID string) {
		t.Helper()
		if err := store.CompletePipelineJob(context.Background(), PipelineCompletion{
			JobID: jobID, LeaseToken: lease, SessionID: sessID, StatsJSON: "{}", Now: base.Add(time.Minute),
		}); err != nil {
			t.Fatalf("complete %s: %v", sessID, err)
		}
	}

	complete("j-bu", untrustedLease, "bean-untrusted")
	complete("j-bn", noiseLease, "bean-noise")
	complete("j-bd", dismissedLease, "bean-dismissed")
	complete("j-dg", dualLease, "dual-g")

	for _, id := range []string{"bean-untrusted", "bean-noise", "bean-dismissed"} {
		sess, err := store.GetSession(ctx, id)
		if err != nil {
			t.Fatalf("GetSession %s: %v", id, err)
		}
		if sess.DuplicateOfSessionID != "" {
			t.Fatalf("session %s should not be folded, got duplicate_of=%q", id, sess.DuplicateOfSessionID)
		}
	}
}

func TestOpenUpgradesLegacyMainSchemaWithoutDedupColumns(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy_main.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	legacySchema := `
CREATE TABLE sessions (
	id TEXT PRIMARY KEY,
	session_client_id TEXT,
	title TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'meeting' CHECK (kind IN ('meeting', 'conversation', 'voice_note', 'media_or_noise')),
	source_recording_id TEXT NOT NULL DEFAULT '',
	source_type TEXT NOT NULL,
	source_app TEXT NOT NULL DEFAULT '',
	device_name TEXT NOT NULL DEFAULT '',
	started_at TEXT NOT NULL,
	ended_at TEXT NOT NULL,
	duration_ms INTEGER NOT NULL DEFAULT 0,
	primary_asset_id TEXT,
	status TEXT NOT NULL DEFAULT 'queued',
	summary TEXT NOT NULL DEFAULT '',
	key_conclusions_json TEXT NOT NULL DEFAULT '[]',
	tags_json TEXT NOT NULL DEFAULT '[]',
	stats_json TEXT NOT NULL DEFAULT '{}',
	timestamp_trusted INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);
INSERT INTO sessions (
	id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at
) VALUES (
	'legacy-sess-1', '历史会话', 'meeting', 'desktop_macos',
	'2026-12-10T01:00:00Z', '2026-12-10T01:20:00Z', 1200000, 'done',
	'2026-12-10T01:20:00Z', '2026-12-10T01:20:00Z'
);
`
	if _, err := rawDB.ExecContext(ctx, legacySchema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open on legacy main DB failed: %v", err)
	}
	defer store.Close()

	sess, err := store.GetSession(ctx, "legacy-sess-1")
	if err != nil {
		t.Fatalf("GetSession legacy-sess-1: %v", err)
	}
	if sess.Title != "历史会话" || sess.DuplicateOfSessionID != "" || sess.DedupDismissed {
		t.Fatalf("upgraded legacy session unexpected: %+v", sess)
	}

	var idxExists int
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_sessions_duplicate_of'
	`).Scan(&idxExists); err != nil || idxExists != 1 {
		t.Fatalf("idx_sessions_duplicate_of count=%d err=%v, want 1", idxExists, err)
	}
}

func TestDeleteSecondaryDualInUnionCoverageReevaluatesFoldedExternal(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "union_delete.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

	dual1Segs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 25_000, Text: "第一场晨会同步客户端录音权限和本地缓存清理方案进度。"},
	}
	dual2Segs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 10_000, EndMs: 25_000, Text: "第二场架构会确认离线文本去重算法与单次检索事务快照优化方案。"},
		{SpeakerLabel: "spk_0", Channel: "right", StartMs: 30_000, EndMs: 45_000, Text: "同意，发布前需要把全量并发测试和旧数据库升级测试都跑通过。"},
	}
	beanSegs := []TranscriptSegment{
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 10_000, EndMs: 25_000, Text: "第一场晨会同步客户端录音权限和本地缓存清理方案进度。"},
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 370_000, EndMs: 385_000, Text: "第二场架构会确认离线文本去重算法与单次检索事务快照优化方案。"},
		{SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 390_000, EndMs: 405_000, Text: "同意，发布前需要把全量并发测试和旧数据库升级测试都跑通过。"},
	}

	l1 := seedSessionForDedupTest(t, store, "dual-secondary", "a-d1", "j-d1", "dual_me_remote", SessionKindMeeting,
		base, base.Add(5*time.Minute), true, dual1Segs)
	l2 := seedSessionForDedupTest(t, store, "dual-primary", "a-d2", "j-d2", "dual_me_remote", SessionKindMeeting,
		base.Add(6*time.Minute), base.Add(15*time.Minute), true, dual2Segs)
	lb := seedSessionForDedupTest(t, store, "bean-union", "a-b", "j-b", "mono_mixed", SessionKindConversation,
		base, base.Add(15*time.Minute), true, beanSegs)

	for _, c := range []PipelineCompletion{
		{JobID: "j-d1", LeaseToken: l1, SessionID: "dual-secondary", StatsJSON: "{}", Now: base.Add(1 * time.Minute)},
		{JobID: "j-d2", LeaseToken: l2, SessionID: "dual-primary", StatsJSON: "{}", Now: base.Add(7 * time.Minute)},
		{JobID: "j-b", LeaseToken: lb, SessionID: "bean-union", StatsJSON: "{}", Now: base.Add(1 * time.Minute)},
	} {
		if err := store.CompletePipelineJob(ctx, c); err != nil {
			t.Fatalf("CompletePipelineJob %s: %v", c.SessionID, err)
		}
	}

	beanBefore, err := store.GetSession(ctx, "bean-union")
	if err != nil {
		t.Fatalf("GetSession bean-union: %v", err)
	}
	if beanBefore.DuplicateOfSessionID != "dual-primary" {
		t.Fatalf("bean-union duplicate_of = %q, want dual-primary", beanBefore.DuplicateOfSessionID)
	}

	if _, err := store.DeleteSession(ctx, "dual-secondary"); err != nil {
		t.Fatalf("DeleteSession dual-secondary: %v", err)
	}

	beanAfter, err := store.GetSession(ctx, "bean-union")
	if err != nil {
		t.Fatalf("GetSession bean-union after secondary delete: %v", err)
	}
	if beanAfter.DuplicateOfSessionID != "" {
		t.Fatalf("bean-union should resurface after deleting secondary dual, got duplicate_of=%q", beanAfter.DuplicateOfSessionID)
	}
}

func TestNoiseDualCannotFoldExternalSession(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "noise_dual.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	segs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 18_000, Text: "这段会议内容用来确认被标成媒体杂音的双轨会话不会隐藏外部录音。"},
		{SpeakerLabel: "spk_0", Channel: "right", StartMs: 22_000, EndMs: 36_000, Text: "只要双轨处于杂音分类，外部真实交谈会话必须继续保持可见状态。"},
	}

	ld := seedSessionForDedupTest(t, store, "dual-noise", "a-dn", "j-dn", "dual_me_remote", SessionKindMediaOrNoise,
		base, base.Add(10*time.Minute), true, segs)
	lb := seedSessionForDedupTest(t, store, "bean-visible", "a-bv", "j-bv", "mono_mixed", SessionKindConversation,
		base, base.Add(10*time.Minute), true, segs)

	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: "j-dn", LeaseToken: ld, SessionID: "dual-noise", Kind: SessionKindMediaOrNoise, StatsJSON: "{}", Now: base.Add(1 * time.Minute),
	}); err != nil {
		t.Fatalf("complete dual-noise: %v", err)
	}
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: "j-bv", LeaseToken: lb, SessionID: "bean-visible", Kind: SessionKindConversation, StatsJSON: "{}", Now: base.Add(1 * time.Minute),
	}); err != nil {
		t.Fatalf("complete bean-visible: %v", err)
	}

	beanSess, err := store.GetSession(ctx, "bean-visible")
	if err != nil {
		t.Fatalf("GetSession bean-visible: %v", err)
	}
	if beanSess.DuplicateOfSessionID != "" {
		t.Fatalf("media_or_noise dual must not fold external session, got duplicate_of=%q", beanSess.DuplicateOfSessionID)
	}
}

func TestFailedOrInvalidatedDualReevaluatesFoldedChildren(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "failed_dual.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	segs := []TranscriptSegment{
		{SpeakerLabel: "[我]", Channel: "left", StartMs: 5_000, EndMs: 18_000, Text: "我们今天核对双轨会话追加切片失败后对已折叠外部录音的影响。"},
		{SpeakerLabel: "spk_0", Channel: "right", StartMs: 22_000, EndMs: 36_000, Text: "一旦双轨进入失败状态或被标成杂音，外部录音必须立刻解绑恢复可见。"},
	}

	ld := seedSessionForDedupTest(t, store, "dual-f", "a-df", "j-df", "dual_me_remote", SessionKindMeeting,
		base, base.Add(10*time.Minute), true, segs)
	lb := seedSessionForDedupTest(t, store, "bean-f", "a-bf", "j-bf", "mono_mixed", SessionKindConversation,
		base, base.Add(10*time.Minute), true, segs)

	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: "j-df", LeaseToken: ld, SessionID: "dual-f", Kind: SessionKindMeeting, StatsJSON: "{}", Now: base.Add(1 * time.Minute),
	}); err != nil {
		t.Fatalf("complete dual-f: %v", err)
	}
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: "j-bf", LeaseToken: lb, SessionID: "bean-f", Kind: SessionKindConversation, StatsJSON: "{}", Now: base.Add(1 * time.Minute),
	}); err != nil {
		t.Fatalf("complete bean-f: %v", err)
	}

	beanBefore, err := store.GetSession(ctx, "bean-f")
	if err != nil || beanBefore.DuplicateOfSessionID != "dual-f" {
		t.Fatalf("expected bean-f folded under dual-f, got (%+v, %v)", beanBefore, err)
	}

	nowStr := FormatTimestamp(base.Add(2 * time.Minute))
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, role, source_type, channel_layout, codec,
			started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at
		) VALUES ('a-df-2', 'dual-f', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 60000, 'sha-a-df-2', 512, 'archive/2026/12/x2.wav', '{}', ?)
	`, FormatTimestamp(base.Add(10*time.Minute)), FormatTimestamp(base.Add(11*time.Minute)), nowStr); err != nil {
		t.Fatalf("insert second chunk asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET status = 'processing', updated_at = ? WHERE id = 'dual-f'
	`, nowStr); err != nil {
		t.Fatalf("mark dual-f processing: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, raw_recording_id, job_type, status, stage, attempts, max_attempts, lease_until, lease_token, created_at, updated_at)
		VALUES ('j-df-2', 'dual-f', 'a-df-2', NULL, 'transcribe', 'processing', 'transcribing', 3, 3, ?, 'lease-df-2', ?, ?)
	`, FormatTimestamp(base.Add(20*time.Minute)), nowStr, nowStr); err != nil {
		t.Fatalf("insert second chunk job: %v", err)
	}

	if err := store.FailJob(ctx, "j-df-2", "lease-df-2", "asr failed", base.Add(3*time.Minute)); err != nil {
		t.Fatalf("FailJob j-df-2: %v", err)
	}

	beanAfterFail, err := store.GetSession(ctx, "bean-f")
	if err != nil || beanAfterFail.DuplicateOfSessionID != "" {
		t.Fatalf("bean-f must resurface when dual-f fails, got (%+v, %v)", beanAfterFail, err)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE sessions SET duplicate_of_session_id = 'dual-f' WHERE id = 'bean-f'
	`); err != nil {
		t.Fatalf("seed legacy bound child on failed dual: %v", err)
	}
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET kind = ? WHERE id = 'dual-f'`, SessionKindMediaOrNoise); err != nil {
			return err
		}
		return ReconcileSessionDuplicatesTx(ctx, tx, "dual-f", FormatTimestamp(base.Add(4*time.Minute)))
	}); err != nil {
		t.Fatalf("ReconcileSessionDuplicatesTx on failed noise dual: %v", err)
	}
	beanAfterNoise, err := store.GetSession(ctx, "bean-f")
	if err != nil || beanAfterNoise.DuplicateOfSessionID != "" {
		t.Fatalf("bean-f must resurface when failed dual-f is marked media_or_noise, got (%+v, %v)", beanAfterNoise, err)
	}
}

func TestNonDualCrossSourceDedupPlaudAndAnkerConvergenceAndPromotion(t *testing.T) {
	ctx := t.Context()
	base := time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC)

	plaudSegs := []TranscriptSegment{
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2_000, EndMs: 12_000, Text: "我们今天在咖啡馆同步一下个人语音记忆系统的跨源去重实现方案。"},
		{SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 14_000, EndMs: 26_000, Text: "如果同时带了 Plaud 和安克录音豆，应该自动选信息更完整的为主会话。"},
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 28_000, EndMs: 40_000, Text: "并且用户随时可以在管理台一键取消折叠，不能丢失任何原始转写记录。"},
	}
	ankerSegs := []TranscriptSegment{
		{SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 2_000, EndMs: 12_000, Text: "我们今天在咖啡馆同步一下个人语音记忆系统的跨源去重实现方案"},
		{SpeakerLabel: "spk_1", Channel: "mixed", StartMs: 14_000, EndMs: 26_000, Text: "如果同时带了 Plaud 和安克录音豆，应该自动选信息更完整的为主会话"},
	}

	for _, plaudFirst := range []bool{true, false} {
		name := "anker_first"
		if plaudFirst {
			name = "plaud_first"
		}
		t.Run(name, func(t *testing.T) {
			store, err := Open(ctx, filepath.Join(t.TempDir(), name+".db"))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer store.Close()

			plaudLease := seedSessionForDedupTest(t, store, "plaud-1", "a-plaud", "j-plaud", "mono_mixed", SessionKindConversation,
				base, base.Add(10*time.Minute), true, plaudSegs)
			ankerLease := seedSessionForDedupTest(t, store, "anker-1", "a-anker", "j-anker", "mono_mixed", SessionKindConversation,
				base.Add(30*time.Second), base.Add(9*time.Minute+30*time.Second), true, ankerSegs)

			completePlaud := func() {
				if err := store.CompletePipelineJob(ctx, PipelineCompletion{
					JobID: "j-plaud", LeaseToken: plaudLease, SessionID: "plaud-1", StatsJSON: "{}", Now: base.Add(time.Minute),
				}); err != nil {
					t.Fatalf("complete plaud: %v", err)
				}
			}
			completeAnker := func() {
				if err := store.CompletePipelineJob(ctx, PipelineCompletion{
					JobID: "j-anker", LeaseToken: ankerLease, SessionID: "anker-1", StatsJSON: "{}", Now: base.Add(time.Minute),
				}); err != nil {
					t.Fatalf("complete anker: %v", err)
				}
			}

			if plaudFirst {
				completePlaud()
				completeAnker()
			} else {
				completeAnker()
				completePlaud()
			}

			plaudSess, err := store.GetSession(ctx, "plaud-1")
			if err != nil {
				t.Fatalf("GetSession plaud: %v", err)
			}
			ankerSess, err := store.GetSession(ctx, "anker-1")
			if err != nil {
				t.Fatalf("GetSession anker: %v", err)
			}
			if plaudSess.DuplicateOfSessionID != "" {
				t.Fatalf("plaud-1 should be elected primary, got duplicate_of=%q", plaudSess.DuplicateOfSessionID)
			}
			if ankerSess.DuplicateOfSessionID != "plaud-1" {
				t.Fatalf("anker-1 duplicate_of_session_id = %q, want plaud-1", ankerSess.DuplicateOfSessionID)
			}

			// Manual unfold (dedup_dismissed = 1) keeps both sessions independent even after re-reconciliation.
			if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET duplicate_of_session_id = '', dedup_dismissed = 1 WHERE id = 'anker-1'`); err != nil {
					return err
				}
				return ReconcileSessionDuplicatesTx(ctx, tx, "plaud-1", FormatTimestamp(base.Add(2*time.Minute)))
			}); err != nil {
				t.Fatalf("reconcile after unfold: %v", err)
			}
			plaudAfterUnfold, _ := store.GetSession(ctx, "plaud-1")
			ankerAfterUnfold, _ := store.GetSession(ctx, "anker-1")
			if plaudAfterUnfold.DuplicateOfSessionID != "" || ankerAfterUnfold.DuplicateOfSessionID != "" {
				t.Fatalf("after manual unfold both must remain independent: plaud=%q anker=%q",
					plaudAfterUnfold.DuplicateOfSessionID, ankerAfterUnfold.DuplicateOfSessionID)
			}

			// Re-enable dedup on anker-1 and add a dual-track session -> dual-track beats both!
			if _, err := store.Writer().ExecContext(ctx, `UPDATE sessions SET dedup_dismissed = 0 WHERE id = 'anker-1'`); err != nil {
				t.Fatalf("reset dedup_dismissed: %v", err)
			}
			dualLease := seedSessionForDedupTest(t, store, "dual-win", "a-dual-win", "j-dual-win", "dual_me_remote", SessionKindMeeting,
				base, base.Add(10*time.Minute), true, plaudSegs)
			if err := store.CompletePipelineJob(ctx, PipelineCompletion{
				JobID: "j-dual-win", LeaseToken: dualLease, SessionID: "dual-win", StatsJSON: "{}", Now: base.Add(3 * time.Minute),
			}); err != nil {
				t.Fatalf("complete dual-win: %v", err)
			}
			plaudUnderDual, _ := store.GetSession(ctx, "plaud-1")
			ankerUnderDual, _ := store.GetSession(ctx, "anker-1")
			if plaudUnderDual.DuplicateOfSessionID != "dual-win" || ankerUnderDual.DuplicateOfSessionID != "dual-win" {
				t.Fatalf("dual-track must beat both non-duals: plaud=%q anker=%q",
					plaudUnderDual.DuplicateOfSessionID, ankerUnderDual.DuplicateOfSessionID)
			}

			// Delete dual-win -> plaud-1 promoted back to primary, anker-1 folds back to plaud-1!
			if _, err := store.DeleteSession(ctx, "dual-win"); err != nil {
				t.Fatalf("DeleteSession dual-win: %v", err)
			}
			plaudPromoted, _ := store.GetSession(ctx, "plaud-1")
			ankerRefolded, _ := store.GetSession(ctx, "anker-1")
			if plaudPromoted.DuplicateOfSessionID != "" || ankerRefolded.DuplicateOfSessionID != "plaud-1" {
				t.Fatalf("after deleting dual-win: plaud=%q (want ''), anker=%q (want plaud-1)",
					plaudPromoted.DuplicateOfSessionID, ankerRefolded.DuplicateOfSessionID)
			}

			// Delete primary plaud-1 -> anker-1 promoted to primary!
			if _, err := store.DeleteSession(ctx, "plaud-1"); err != nil {
				t.Fatalf("DeleteSession plaud-1: %v", err)
			}
			ankerPromoted, _ := store.GetSession(ctx, "anker-1")
			if ankerPromoted.DuplicateOfSessionID != "" {
				t.Fatalf("after deleting plaud-1, anker-1 must become primary, got duplicate_of=%q", ankerPromoted.DuplicateOfSessionID)
			}
		})
	}
}
