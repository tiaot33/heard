package db

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
	"uuid"
)

func seedTestJob(t *testing.T, store *Store, maxAttempts int) (sessionID, assetID, jobID string) {
	t.Helper()
	ctx := t.Context()
	now := FormatTimestamp(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	sessionID = uuid.NewV7().String()
	assetID = uuid.NewV7().String()
	jobID = uuid.NewV7().String()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES (?, '', 'desktop_macos', ?, ?, 60000, ?, 'queued', ?, ?)
	`, sessionID, now, now, assetID, now, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, role, source_type, channel_layout, started_at, ended_at,
			duration_ms, sha256, byte_size, storage_path, meta_json, created_at
		) VALUES (?, ?, 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 60000, ?, 1024, 'archive/2026/12/test.wav', '{}', ?)
	`, assetID, sessionID, now, now, uuid.NewV7().String(), now); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES (?, ?, ?, 'transcribe', 'queued', 'ingested', 0, ?, ?, ?)
	`, jobID, sessionID, assetID, maxAttempts, now, now); err != nil {
		t.Fatalf("insert job: %v", err)
	}
	return sessionID, assetID, jobID
}

func TestClaimLeaseExpiryBackoffAndFencing(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "pipeline.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	_, _, jobID := seedTestJob(t, store, 3)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	job, ok, err := store.ClaimNextJob(ctx, t0, 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob(t0) = (%+v, %v, %v), want claimed", job, ok, err)
	}
	if job.ID != jobID || job.Attempts != 1 || job.Status != "processing" {
		t.Fatalf("unexpected claimed job: %+v", job)
	}

	// Still leased at t0+1m -> not claimable.
	if _, ok, err := store.ClaimNextJob(ctx, t0.Add(time.Minute), 5*time.Minute); err != nil || ok {
		t.Fatalf("expected no claimable job while lease active, got ok=%v err=%v", ok, err)
	}

	// Lease expired at t0+6m -> reclaimed cleanly as attempt 2!
	job2, ok, err := store.ClaimNextJob(ctx, t0.Add(6*time.Minute), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob(expired) = (%+v, %v, %v), want reclaimed", job2, ok, err)
	}
	if job2.Attempts != 2 {
		t.Fatalf("reclaimed attempts = %d, want 2", job2.Attempts)
	}

	// Stale worker (attempt 1 lease token) must be fenced out.
	if err := store.RenewJobLease(ctx, jobID, job.LeaseToken, t0.Add(6*time.Minute), 5*time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for stale lease token, got %v", err)
	}
	if err := store.UpdateJobStage(ctx, jobID, job.LeaseToken, "transcribing", t0.Add(6*time.Minute)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stage update for stale lease token, got %v", err)
	}

	// Requeue with backoff delay of 30s.
	retryAt := t0.Add(6*time.Minute + 30*time.Second)
	if err := store.RequeueJob(ctx, jobID, job2.LeaseToken, retryAt, "temporary 503", t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("RequeueJob: %v", err)
	}
	// Before retryAt -> not claimable.
	if _, ok, err := store.ClaimNextJob(ctx, t0.Add(6*time.Minute+10*time.Second), 5*time.Minute); err != nil || ok {
		t.Fatalf("expected backoff to prevent claim before retryAt, got ok=%v err=%v", ok, err)
	}
	// At retryAt -> claimable as attempt 3.
	job3, ok, err := store.ClaimNextJob(ctx, retryAt, 5*time.Minute)
	if err != nil || !ok || job3.Attempts != 3 {
		t.Fatalf("ClaimNextJob(retryAt) = (%+v, %v, %v), want attempt 3", job3, ok, err)
	}

	// If attempt 3 lease expires at max_attempts=3, next ClaimNextJob dead-letters it.
	if _, ok, err := store.ClaimNextJob(ctx, retryAt.Add(6*time.Minute), 5*time.Minute); err != nil || ok {
		t.Fatalf("expected exhausted expired job to be dead-lettered, got ok=%v err=%v", ok, err)
	}
	finalJob, err := store.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if finalJob.Status != "failed" || finalJob.Stage != "failed" {
		t.Fatalf("finalJob = %+v, want status=failed stage=failed", finalJob)
	}
}

func TestLeaseFencingWithoutContenderABAAndSubMillisecondPrecision(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "fencing.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	sessID, assetID, jobID := seedTestJob(t, store, 3)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// Sub-millisecond TTL must not truncate to 0 and allow same-timestamp reclaim.
	jSub, ok, err := store.ClaimNextJob(ctx, t0, 500*time.Microsecond)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob(500us) = (%+v, %v, %v)", jSub, ok, err)
	}
	if _, ok2, err := store.ClaimNextJob(ctx, t0, 500*time.Microsecond); err != nil || ok2 {
		t.Fatalf("same-timestamp reclaim must fail for 500us TTL, got ok=%v err=%v", ok2, err)
	}

	// Lease expiry without any competing worker must fail fenced writes with ErrLeaseLost.
	expiredAt := t0.Add(time.Millisecond)
	if err := store.RenewJobLease(ctx, jobID, jSub.LeaseToken, expiredAt, time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("RenewJobLease after expiry = %v, want ErrLeaseLost", err)
	}
	if err := store.UpdateJobStage(ctx, jobID, jSub.LeaseToken, "transcribing", expiredAt); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("UpdateJobStage after expiry = %v, want ErrLeaseLost", err)
	}
	if _, err := store.SaveAssetTranscript(ctx, jobID, jSub.LeaseToken, sessID, assetID, nil, expiredAt); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("SaveAssetTranscript after expiry = %v, want ErrLeaseLost", err)
	}
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: jobID, LeaseToken: jSub.LeaseToken, SessionID: sessID, Now: expiredAt,
	}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("CompletePipelineJob after expiry = %v, want ErrLeaseLost", err)
	}

	// Lease ABA after ReleaseJobOnShutdown: attempts resets back to same number, but LeaseToken differs.
	sess2, _, job2ID := seedTestJob(t, store, 3)
	// First reclaim expired job1 so queue picks job2 cleanly after settling job1.
	_, _, _ = store.ClaimNextJob(ctx, expiredAt, time.Minute)
	_ = store.FailJob(ctx, jobID, func() string { j, _ := store.GetJob(ctx, jobID); return j.LeaseToken }(), "done", expiredAt)

	claim1, ok, err := store.ClaimNextJob(ctx, t0.Add(time.Second), 5*time.Minute)
	if err != nil || !ok || claim1.ID != job2ID || claim1.Attempts != 1 {
		t.Fatalf("first claim = (%+v, %v, %v)", claim1, ok, err)
	}
	if err := store.ReleaseJobOnShutdown(ctx, job2ID, claim1.LeaseToken, t0.Add(2*time.Second)); err != nil {
		t.Fatalf("ReleaseJobOnShutdown: %v", err)
	}
	claim2, ok, err := store.ClaimNextJob(ctx, t0.Add(3*time.Second), 5*time.Minute)
	if err != nil || !ok || claim2.ID != job2ID || claim2.Attempts != 1 {
		t.Fatalf("second claim after shutdown = (%+v, %v, %v)", claim2, ok, err)
	}
	if claim2.LeaseToken == claim1.LeaseToken {
		t.Fatalf("expected distinct lease tokens after release/reclaim, got %q", claim2.LeaseToken)
	}
	if err := store.CompletePipelineJob(ctx, PipelineCompletion{
		JobID: job2ID, LeaseToken: claim1.LeaseToken, SessionID: sess2, Summary: "stale", Now: t0.Add(4 * time.Second),
	}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale token after ABA must fail with ErrLeaseLost, got %v", err)
	}
	if err := store.UpdateJobStage(ctx, job2ID, claim2.LeaseToken, "transcribing", t0.Add(4*time.Second)); err != nil {
		t.Fatalf("fresh token UpdateJobStage failed: %v", err)
	}
}
