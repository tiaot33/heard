package db

import (
	"path/filepath"
	"testing"
	"time"
)

func TestDeferJobBackoffPreservesAttemptsAndWakeDeferredJobs(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(base)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-defer', 'Defer Test', 'desktop_macos', ?, ?, 10000, 'queued', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-defer', 's-defer', 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 10000, 'sha-defer', 100, 'archive/2026/12/a.ogg', '{}', ?)
	`, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('j-defer', 's-defer', 'a-defer', 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, nowStr, nowStr); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	// Simulate 5 consecutive compute-unavailable deferrals (well beyond max_attempts=3).
	cur := base
	for i := 1; i <= 5; i++ {
		job, ok, err := store.ClaimNextJob(ctx, cur, 5*time.Minute)
		if err != nil || !ok {
			t.Fatalf("ClaimNextJob[%d] = (%v, %v), want claimed", i, ok, err)
		}
		if job.Attempts != 1 {
			t.Fatalf("ClaimNextJob[%d] attempts = %d, want 1 (attempts must not burn across defers)", i, job.Attempts)
		}

		deferCount, retryAt, err := store.DeferJob(ctx, job.ID, job.LeaseToken, "503 node sleeping", cur, func(n int) time.Time {
			return cur.Add(time.Duration(n) * time.Minute)
		})
		if err != nil {
			t.Fatalf("DeferJob[%d]: %v", i, err)
		}
		if deferCount != i {
			t.Fatalf("deferCount = %d, want %d", deferCount, i)
		}

		// Not claimable before retryAt.
		if _, claimedEarly, err := store.ClaimNextJob(ctx, retryAt.Add(-time.Second), 5*time.Minute); err != nil || claimedEarly {
			t.Fatalf("job should not be claimed before retryAt: (%v, %v)", claimedEarly, err)
		}
		cur = retryAt.Add(time.Second)
	}

	// Verify job stayed queued with 0 burned attempts and future lease_until.
	jAfter, err := store.GetJob(ctx, "j-defer")
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if jAfter.Status != "queued" || jAfter.Attempts != 0 {
		t.Fatalf("expected queued with 0 attempts after 5 defers, got %+v", jAfter)
	}

	// Re-defer for 20 minutes, then call WakeDeferredJobs and verify immediate claimability.
	job, ok, err := store.ClaimNextJob(ctx, cur, 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim before wake: (%v, %v)", ok, err)
	}
	if _, _, err := store.DeferJob(ctx, job.ID, job.LeaseToken, "offline", cur, func(_ int) time.Time {
		return cur.Add(20 * time.Minute)
	}); err != nil {
		t.Fatalf("DeferJob 20m: %v", err)
	}

	woken, err := store.WakeDeferredJobs(ctx, cur.Add(5*time.Second))
	if err != nil {
		t.Fatalf("WakeDeferredJobs: %v", err)
	}
	if woken != 1 {
		t.Fatalf("WakeDeferredJobs = %d, want 1", woken)
	}
	wokenJob, ok, err := store.ClaimNextJob(ctx, cur.Add(5*time.Second), 5*time.Minute)
	if err != nil || !ok || wokenJob.ID != "j-defer" {
		t.Fatalf("expected immediate claim after WakeDeferredJobs, got (%+v, %v, %v)", wokenJob, ok, err)
	}
}

func TestSaveAssetTrackTranscriptCheckpointAndFinalize(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-dual', 'Dual Checkpoint', 'desktop_macos', ?, ?, 20000, 'queued', ?, ?)
	`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES ('a-dual', 's-dual', 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 20000, 'sha-dual', 200, 'archive/2026/12/d.ogg', '{}', ?)
	`, nowStr, nowStr, nowStr); err != nil {
		t.Fatalf("seed asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES ('j-dual', 's-dual', 'a-dual', 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, nowStr, nowStr); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	job, ok, err := store.ClaimNextJob(ctx, now, 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob: (%v, %v)", ok, err)
	}

	// Checkpoint left track (asr_done remains false).
	leftSegs := []TranscriptSegment{
		{SessionID: "s-dual", AssetID: "a-dual", Seq: 0, SpeakerLabel: "[我]", Channel: "left", StartMs: 500, EndMs: 2000, Text: "我先说一下背景", CreatedAt: nowStr},
		{SessionID: "s-dual", AssetID: "a-dual", Seq: 1, SpeakerLabel: "[我]", Channel: "left", StartMs: 6000, EndMs: 7500, Text: "补充第二点", CreatedAt: nowStr},
	}
	if _, err := store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, "s-dual", "a-dual", "left", leftSegs, false, now); err != nil {
		t.Fatalf("SaveAssetTrackTranscript left: %v", err)
	}

	assetMid, err := store.GetAudioAsset(ctx, "a-dual")
	if err != nil {
		t.Fatalf("GetAudioAsset mid: %v", err)
	}
	if assetMid.ASRDone || assetMid.ASRTracksDone != "left" || !HasASRTrackDone(assetMid.ASRTracksDone, "left") || HasASRTrackDone(assetMid.ASRTracksDone, "right") {
		t.Fatalf("unexpected asset checkpoint state: asr_done=%v tracks=%q", assetMid.ASRDone, assetMid.ASRTracksDone)
	}

	// Now save right track and mark ASR done.
	rightSegs := []TranscriptSegment{
		{SessionID: "s-dual", AssetID: "a-dual", Seq: 0, SpeakerLabel: "spk_0", Channel: "right", StartMs: 2500, EndMs: 4500, Text: "好的没问题", CreatedAt: nowStr},
	}
	snap, err := store.SaveAssetTrackTranscript(ctx, job.ID, job.LeaseToken, "s-dual", "a-dual", "right", rightSegs, true, now)
	if err != nil {
		t.Fatalf("SaveAssetTrackTranscript right: %v", err)
	}

	assetDone, err := store.GetAudioAsset(ctx, "a-dual")
	if err != nil {
		t.Fatalf("GetAudioAsset done: %v", err)
	}
	if !assetDone.ASRDone || assetDone.ASRTracksDone != "left,right" {
		t.Fatalf("unexpected final asset state: asr_done=%v tracks=%q", assetDone.ASRDone, assetDone.ASRTracksDone)
	}
	if !snap.AllPrimaryDone || len(snap.Segments) != 3 {
		t.Fatalf("unexpected snapshot: allDone=%v segs=%d", snap.AllPrimaryDone, len(snap.Segments))
	}
	if snap.Segments[0].Text != "我先说一下背景" || snap.Segments[1].Text != "好的没问题" || snap.Segments[2].Text != "补充第二点" {
		t.Fatalf("unexpected merged segment order: %+v", snap.Segments)
	}
	for i, seg := range snap.Segments {
		if seg.Seq != i {
			t.Fatalf("segment[%d].Seq = %d, want %d", i, seg.Seq, i)
		}
	}
}

func TestRetryAllFailedJobsResetsJobsAndSkipsDuplicateVoiceprint(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	nowStr := FormatTimestamp(now)

	// Seed failed transcribe session, failed raw recording slice, and two voiceprint jobs for one session.
	for _, stmt := range []string{
		`INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		 VALUES ('s1', 'Failed S1', 'desktop_macos', '` + nowStr + `', '` + nowStr + `', 5000, 'failed', '` + nowStr + `', '` + nowStr + `')`,
		`INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		 VALUES ('a1', 's1', 'primary', 'desktop_macos', 'mono_mixed', '` + nowStr + `', '` + nowStr + `', 5000, 'sha1', 100, 'archive/2026/12/a1.ogg', '{}', '` + nowStr + `')`,
		`INSERT INTO raw_recordings (id, sha256, storage_path, byte_size, source_type, channel_layout, started_at, ended_at, duration_ms, meta_json, status, created_at, updated_at)
		 VALUES ('r1', 'sha-r1', 'archive/2026/12/r1.ogg', 100, 'offline_bean', 'mono_mixed', '` + nowStr + `', '` + nowStr + `', 600000, '{}', 'failed', '` + nowStr + `', '` + nowStr + `')`,
		`INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, defer_count, last_error, created_at, updated_at)
		 VALUES ('j-tr', 's1', 'a1', 'transcribe', 'failed', 'failed', 3, 3, 4, 'err', '` + nowStr + `', '` + nowStr + `')`,
		`INSERT INTO jobs (id, raw_recording_id, job_type, status, stage, attempts, max_attempts, last_error, created_at, updated_at)
		 VALUES ('j-sl', 'r1', 'slice', 'failed', 'failed', 3, 3, 'err', '` + nowStr + `', '` + nowStr + `')`,
		`INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, last_error, created_at, updated_at)
		 VALUES ('j-vp-1', 's1', 'a1', 'voiceprint', 'failed', 'failed', 3, 3, 'err', '` + nowStr + `', '` + nowStr + `')`,
		`INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, last_error, created_at, updated_at)
		 VALUES ('j-vp-2', 's1', 'a1', 'voiceprint', 'failed', 'failed', 3, 3, 'err', '` + nowStr + `', '` + nowStr + `')`,
	} {
		if _, err := store.Writer().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed SQL failed: %v", err)
		}
	}

	res, err := store.RetryAllFailedJobs(ctx, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("RetryAllFailedJobs: %v", err)
	}
	if res.RetriedCount != 3 || res.SkippedCount != 1 || len(res.JobIDs) != 3 {
		t.Fatalf("RetryAllFailedJobs = %+v, want retried=3 skipped=1", res)
	}

	jTr, _ := store.GetJob(ctx, "j-tr")
	if jTr.Status != "queued" || jTr.Attempts != 0 || jTr.LastError != "" {
		t.Fatalf("unexpected j-tr after bulk retry: %+v", jTr)
	}
	s1, _ := store.GetSession(ctx, "s1")
	if s1.Status != "queued" {
		t.Fatalf("session s1 status = %q, want queued", s1.Status)
	}
	r1, _ := store.GetRawRecording(ctx, "r1")
	if r1.Status != "queued" {
		t.Fatalf("raw_recording r1 status = %q, want queued", r1.Status)
	}
}
