package db

import (
	"context"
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
			// Bean clock is shifted +2 minutes from desktop.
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
