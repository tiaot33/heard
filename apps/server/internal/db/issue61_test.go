package db

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestIssue61FailJobPreservesFailedStageAndRetryClearsIt(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	ts := FormatTimestamp(t0)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-fail-stage', 'Test', 'manual_import', ?, ?, 5000, 'a-fail-stage', 'queued', ?, ?)
		`, ts, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a-fail-stage', 's-fail-stage', 'primary', 'manual_import', 'mono_mixed', 'ogg_opus', ?, ?, 5000, 'sha-fail-stage', 100, 'archive/2026/12/a.ogg', '{}', ?)
		`, ts, ts, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('j-fail-stage', 's-fail-stage', 'a-fail-stage', 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
		`, ts, ts)
		return err
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	claimed, ok, err := store.ClaimNextJob(ctx, t0, 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", claimed, ok, err)
	}
	if err := store.UpdateJobStage(ctx, claimed.ID, claimed.LeaseToken, "transcribing", t0.Add(time.Second)); err != nil {
		t.Fatalf("UpdateJobStage: %v", err)
	}
	if err := store.FailJob(ctx, claimed.ID, claimed.LeaseToken, "upstream 400 bad audio", t0.Add(2*time.Second)); err != nil {
		t.Fatalf("FailJob: %v", err)
	}

	got, err := store.GetJob(ctx, claimed.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if got.Status != "failed" || got.FailedStage != "transcribing" || got.LastError != "upstream 400 bad audio" {
		t.Fatalf("GetJob after FailJob = %+v, want status=failed failed_stage=transcribing", got)
	}

	// Verify ListJobs and GetSessionLatestJob also expose failed_stage.
	listed, err := store.ListJobs(ctx, "failed", 10)
	if err != nil || len(listed) != 1 || listed[0].FailedStage != "transcribing" {
		t.Fatalf("ListJobs(failed) = (%+v, %v), want 1 item with failed_stage=transcribing", listed, err)
	}
	latest, hasLatest, err := store.GetSessionLatestJob(ctx, "s-fail-stage")
	if err != nil || !hasLatest || latest.FailedStage != "transcribing" {
		t.Fatalf("GetSessionLatestJob = (%+v, %v, %v), want failed_stage=transcribing", latest, hasLatest, err)
	}

	// Verify RetryFailedJob clears failed_stage.
	retried, err := store.RetryFailedJob(ctx, claimed.ID, t0.Add(3*time.Second))
	if err != nil {
		t.Fatalf("RetryFailedJob: %v", err)
	}
	if retried.Status != "queued" || retried.FailedStage != "" || retried.LastError != "" {
		t.Fatalf("retried job = %+v, want status=queued and cleared failed_stage", retried)
	}
}
