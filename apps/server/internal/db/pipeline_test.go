package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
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

	if _, ok, err := store.ClaimNextJob(ctx, t0.Add(time.Minute), 5*time.Minute); err != nil || ok {
		t.Fatalf("expected no claimable job while lease active, got ok=%v err=%v", ok, err)
	}

	job2, ok, err := store.ClaimNextJob(ctx, t0.Add(6*time.Minute), 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob(expired) = (%+v, %v, %v), want reclaimed", job2, ok, err)
	}
	if job2.Attempts != 2 {
		t.Fatalf("reclaimed attempts = %d, want 2", job2.Attempts)
	}

	if err := store.RenewJobLease(ctx, jobID, job.LeaseToken, t0.Add(6*time.Minute), 5*time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost for stale lease token, got %v", err)
	}
	if err := store.UpdateJobStage(ctx, jobID, job.LeaseToken, "transcribing", t0.Add(6*time.Minute)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stage update for stale lease token, got %v", err)
	}

	retryAt := t0.Add(6*time.Minute + 30*time.Second)
	if err := store.RequeueJob(ctx, jobID, job2.LeaseToken, retryAt, "temporary 503", t0.Add(6*time.Minute)); err != nil {
		t.Fatalf("RequeueJob: %v", err)
	}
	if _, ok, err := store.ClaimNextJob(ctx, t0.Add(6*time.Minute+10*time.Second), 5*time.Minute); err != nil || ok {
		t.Fatalf("expected backoff to prevent claim before retryAt, got ok=%v err=%v", ok, err)
	}
	job3, ok, err := store.ClaimNextJob(ctx, retryAt, 5*time.Minute)
	if err != nil || !ok || job3.Attempts != 3 {
		t.Fatalf("ClaimNextJob(retryAt) = (%+v, %v, %v), want attempt 3", job3, ok, err)
	}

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

	jSub, ok, err := store.ClaimNextJob(ctx, t0, 500*time.Microsecond)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob(500us) = (%+v, %v, %v)", jSub, ok, err)
	}
	if _, ok2, err := store.ClaimNextJob(ctx, t0, 500*time.Microsecond); err != nil || ok2 {
		t.Fatalf("same-timestamp reclaim must fail for 500us TTL, got ok=%v err=%v", ok2, err)
	}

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

	reclaimed1, ok, err := store.ClaimNextJob(ctx, expiredAt, time.Minute)
	if err != nil || !ok || reclaimed1.ID != jobID {
		t.Fatalf("reclaim expired job1 = (%+v, %v, %v), want %s", reclaimed1, ok, err, jobID)
	}
	if err := store.FailJob(ctx, jobID, reclaimed1.LeaseToken, "done", expiredAt); err != nil {
		t.Fatalf("FailJob job1: %v", err)
	}
	sess2, _, job2ID := seedTestJob(t, store, 3)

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

func TestCorrectionTwoLayerAndFTS5Sync(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "correction.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	sessID, assetID, jobID := seedTestJob(t, store, 3)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	job, ok, err := store.ClaimNextJob(ctx, t0, 5*time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}

	rawSeg0 := "今天演示飞数妙计和太瑞的接入方案。"
	rawSeg1 := "这部分音频转写完全准确无需修正。"
	snap1, err := store.SaveAssetTranscript(ctx, jobID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 4000, Text: rawSeg0, Confidence: 0.95, CreatedAt: FormatTimestamp(t0)},
		{Seq: 1, SpeakerLabel: "spk_0", Channel: "right", StartMs: 4500, EndMs: 8000, Text: rawSeg1, Confidence: 0.96, CreatedAt: FormatTimestamp(t0)},
	}, t0.Add(time.Second))
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}
	if len(snap1.Segments) != 2 {
		t.Fatalf("len(snap1.Segments) = %d, want 2", len(snap1.Segments))
	}

	assetBefore, err := store.GetAudioAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if !assetBefore.ASRDone || assetBefore.CorrectionDone {
		t.Fatalf("unexpected asset flags before correction: asr_done=%v correction_done=%v", assetBefore.ASRDone, assetBefore.CorrectionDone)
	}

	countFTS := func(q string) int {
		t.Helper()
		var n int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatalf("FTS match %q: %v", q, err)
		}
		return n
	}
	if got := countFTS(`"飞数妙计"`); got != 1 {
		t.Fatalf("raw FTS match 飞数妙计 = %d, want 1", got)
	}
	if got := countFTS(`"飞书妙记"`); got != 0 {
		t.Fatalf("raw FTS match 飞书妙记 = %d, want 0", got)
	}

	if _, err := store.SaveAssetCorrections(ctx, jobID, "wrong-token", sessID, assetID, map[int64]string{
		snap1.Segments[0].ID: "今天演示飞书妙记和Tauri的接入方案。",
	}, t0.Add(2*time.Second)); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("SaveAssetCorrections with bad token = %v, want ErrLeaseLost", err)
	}

	correctedSeg0 := "今天演示飞书妙记和Tauri的接入方案。"
	snap2, err := store.SaveAssetCorrections(ctx, jobID, job.LeaseToken, sessID, assetID, map[int64]string{
		snap1.Segments[0].ID: correctedSeg0,
	}, t0.Add(2*time.Second))
	if err != nil {
		t.Fatalf("SaveAssetCorrections: %v", err)
	}
	if snap2.SnapshotHash == snap1.SnapshotHash {
		t.Fatal("expected SnapshotHash to change after applying corrections")
	}

	assetAfter, err := store.GetAudioAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("GetAudioAsset after correction: %v", err)
	}
	if !assetAfter.CorrectionDone {
		t.Fatal("expected audio_assets.correction_done = 1")
	}

	segs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if segs[0].Text != rawSeg0 {
		t.Fatalf("raw text mutated: got %q, want %q", segs[0].Text, rawSeg0)
	}
	if segs[0].CorrectedText != correctedSeg0 || segs[0].EffectiveText() != correctedSeg0 {
		t.Fatalf("seg0 corrected/effective mismatch: %+v", segs[0])
	}
	if segs[1].Text != rawSeg1 || segs[1].CorrectedText != "" || segs[1].EffectiveText() != rawSeg1 {
		t.Fatalf("seg1 unexpected state: %+v", segs[1])
	}

	if got := countFTS(`"飞书妙记"`); got != 1 {
		t.Fatalf("corrected FTS match 飞书妙记 = %d, want 1", got)
	}
	if got := countFTS(`"Tauri"`); got != 1 {
		t.Fatalf("corrected FTS match Tauri = %d, want 1", got)
	}
	if got := countFTS(`"飞数妙计"`); got != 0 {
		t.Fatalf("stale FTS match 飞数妙计 = %d, want 0", got)
	}

	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM transcript_segments WHERE id = ?`, segs[0].ID); err != nil {
		t.Fatalf("delete corrected segment: %v", err)
	}
	if got := countFTS(`"飞书妙记"`); got != 0 {
		t.Fatalf("deleted segment still matched in FTS: %d", got)
	}
	if got := countFTS(`"完全准确"`); got != 1 {
		t.Fatalf("surviving segment FTS match = %d, want 1", got)
	}
}

func TestFTS5ViewIntegrityAndRebuild(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "fts-integrity.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-up', '', 'desktop_macos', '2026-12-01T10:00:00Z', '2026-12-01T10:05:00Z', 300000, 'done', '2026-12-01T10:00:00Z', '2026-12-01T10:00:00Z')
	`); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s-up', 0, '[我]', 'left', 0, 3000, '今天演示飞数妙计同步。', 0.95, '2026-12-01T10:00:00Z')
	`); err != nil {
		t.Fatalf("seed segment: %v", err)
	}

	countFTS := func(q string) int {
		t.Helper()
		var n int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM transcript_segments_fts WHERE transcript_segments_fts MATCH ?`, q).Scan(&n); err != nil {
			t.Fatalf("FTS match %q: %v", q, err)
		}
		return n
	}

	if got := countFTS(`"飞数妙计"`); got != 1 {
		t.Fatalf("upgraded pre-v5 row FTS match 飞数妙计 = %d, want 1", got)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE transcript_segments SET corrected_text = '今天演示飞书妙记同步。' WHERE session_id = 's-up' AND seq = 0
	`); err != nil {
		t.Fatalf("update corrected_text: %v", err)
	}

	// FTS5 integrity-check with rank=1 must pass against the external content view.
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatalf("FTS5 integrity-check failed: %v", err)
	}

	var highlighted string
	if err := store.Reader().QueryRowContext(ctx, `
		SELECT highlight(transcript_segments_fts, 0, '[', ']')
		FROM transcript_segments_fts
		WHERE transcript_segments_fts MATCH '"飞书妙记"'
	`).Scan(&highlighted); err != nil {
		t.Fatalf("FTS5 highlight failed: %v", err)
	}
	if !strings.Contains(highlighted, "[飞书妙记]") {
		t.Fatalf("highlight = %q, want [飞书妙记]", highlighted)
	}

	// FTS5 rebuild must preserve corrected_text indexing and stay consistent on subsequent updates.
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts) VALUES('rebuild')`); err != nil {
		t.Fatalf("FTS5 rebuild failed: %v", err)
	}
	if got := countFTS(`"飞书妙记"`); got != 1 {
		t.Fatalf("post-rebuild FTS match 飞书妙记 = %d, want 1", got)
	}
	if got := countFTS(`"飞数妙计"`); got != 0 {
		t.Fatalf("post-rebuild FTS match 飞数妙计 = %d, want 0", got)
	}

	if _, err := store.Writer().ExecContext(ctx, `
		UPDATE transcript_segments SET corrected_text = '今天演示新词测试同步。' WHERE session_id = 's-up' AND seq = 0
	`); err != nil {
		t.Fatalf("second update corrected_text: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `INSERT INTO transcript_segments_fts(transcript_segments_fts, rank) VALUES('integrity-check', 1)`); err != nil {
		t.Fatalf("FTS5 integrity-check after second update failed: %v", err)
	}
	if countFTS(`"新词测试"`) != 1 || countFTS(`"飞书妙记"`) != 0 || countFTS(`"飞数妙计"`) != 0 {
		t.Fatalf("unexpected post-second-update FTS counts: 新词=%d 飞书=%d 飞数=%d",
			countFTS(`"新词测试"`), countFTS(`"飞书妙记"`), countFTS(`"飞数妙计"`))
	}
}

func TestSaveAssetCorrectionsRejectsLeaseExpiredDuringWriteLockWait(t *testing.T) {
	ctx := t.Context()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "lock-wait.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer store.Close()

	sessID, assetID, jobID := seedTestJob(t, store, 3)
	claimNow := time.Now().UTC()
	job, ok, err := store.ClaimNextJob(ctx, claimNow, 150*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}
	snap, err := store.SaveAssetTranscript(ctx, jobID, job.LeaseToken, sessID, assetID, []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 3000, Text: "飞数妙计", Confidence: 0.95, CreatedAt: FormatTimestamp(claimNow)},
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}

	// Hold the single writer connection across the 150ms lease deadline.
	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- store.WriteTx(ctx, func(tx *sql.Tx) error {
			close(lockHeld)
			<-releaseLock
			return nil
		})
	}()
	<-lockHeld

	callNow := time.Now().UTC()
	saveDone := make(chan error, 1)
	go func() {
		_, saveErr := store.SaveAssetCorrections(ctx, jobID, job.LeaseToken, sessID, assetID, map[int64]string{
			snap.Segments[0].ID: "飞书妙记",
		}, callNow)
		saveDone <- saveErr
	}()

	time.Sleep(240 * time.Millisecond)
	close(releaseLock)

	if err := <-lockDone; err != nil {
		t.Fatalf("holder WriteTx: %v", err)
	}
	if err := <-saveDone; !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("SaveAssetCorrections after write-lock wait across deadline = %v, want ErrLeaseLost", err)
	}

	asset, err := store.GetAudioAsset(ctx, assetID)
	if err != nil {
		t.Fatalf("GetAudioAsset: %v", err)
	}
	if asset.CorrectionDone {
		t.Fatal("correction_done must stay false when lease expired during write-lock wait")
	}
	segs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil || len(segs) != 1 || segs[0].CorrectedText != "" {
		t.Fatalf("corrected_text must stay empty after ErrLeaseLost, got %+v err=%v", segs, err)
	}
}

func TestTranscriptSegmentsWordsJSONMigrationAndReadWrite(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "legacy-words.db")

	// Simulate a pre-#83 database without the words_json column on transcript_segments.
	legacyDB, err := sql.Open("sqlite", buildDSN(dbPath, true))
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	legacyDDL := `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			session_client_id TEXT,
			title TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT 'meeting',
			source_recording_id TEXT NOT NULL DEFAULT '',
			source_type TEXT NOT NULL,
			source_app TEXT NOT NULL DEFAULT '',
			device_name TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL,
			ended_at TEXT NOT NULL,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			primary_asset_id TEXT,
			status TEXT NOT NULL DEFAULT 'done',
			summary TEXT NOT NULL DEFAULT '',
			key_conclusions_json TEXT NOT NULL DEFAULT '[]',
			tags_json TEXT NOT NULL DEFAULT '[]',
			stats_json TEXT NOT NULL DEFAULT '{}',
			timestamp_trusted INTEGER NOT NULL DEFAULT 1,
			created_at TEXT NOT NULL,
			updated_at TEXT NOT NULL
		);
		CREATE TABLE transcript_segments (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			asset_id TEXT NOT NULL DEFAULT '',
			seq INTEGER NOT NULL,
			speaker_label TEXT NOT NULL DEFAULT '',
			channel TEXT NOT NULL DEFAULT '',
			start_ms INTEGER NOT NULL,
			end_ms INTEGER NOT NULL,
			text TEXT NOT NULL,
			corrected_text TEXT NOT NULL DEFAULT '',
			confidence REAL NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		);
		INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
		VALUES ('s-legacy', '历史会话', 'offline_bean', '2026-12-01T10:00:00Z', '2026-12-01T10:05:00Z', 300000, 'done', '2026-12-01T10:00:00Z', '2026-12-01T10:05:00Z');
		INSERT INTO transcript_segments (session_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES ('s-legacy', 0, 'spk_0', 'mixed', 0, 4000, '历史无词级数据逐字稿', 0.9, '2026-12-01T10:00:00Z');
	`
	if _, err := legacyDB.ExecContext(ctx, legacyDDL); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("seed legacy schema: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	// Open via Store -> InitSchema must migrate transcript_segments to add words_json.
	store, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer store.Close()

	legacySegs, err := store.ListTranscriptSegmentsWithWords(ctx, "s-legacy")
	if err != nil {
		t.Fatalf("ListTranscriptSegmentsWithWords(s-legacy): %v", err)
	}
	if len(legacySegs) != 1 || legacySegs[0].Text != "历史无词级数据逐字稿" || legacySegs[0].WordsJSON != "" {
		t.Fatalf("unexpected migrated legacy segments: %+v", legacySegs)
	}

	// Write new segments with words_json via SaveAssetTranscript and SaveAssetTrackTranscript.
	sessID, assetID, jobID := seedTestJob(t, store, 3)
	now := time.Now().UTC()
	job, ok, err := store.ClaimNextJob(ctx, now, time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimNextJob = (%+v, %v, %v)", job, ok, err)
	}

	wordsJSON := `[{"text":"飞数","start_ms":200,"end_ms":900,"speaker":"[我]","confidence":0.95},{"text":"妙计","start_ms":950,"end_ms":1800,"speaker":"[我]","confidence":0.94}]`
	if _, err := store.SaveAssetTrackTranscript(ctx, jobID, job.LeaseToken, sessID, assetID, "left", []TranscriptSegment{
		{Seq: 0, SpeakerLabel: "[我]", Channel: "left", StartMs: 0, EndMs: 2500, Text: "飞数妙计", Confidence: 0.95, WordsJSON: wordsJSON, CreatedAt: FormatTimestamp(now)},
	}, false, now); err != nil {
		t.Fatalf("SaveAssetTrackTranscript: %v", err)
	}

	assetSegs, err := store.ListAssetTranscriptSegments(ctx, sessID, assetID)
	if err != nil || len(assetSegs) != 1 || assetSegs[0].WordsJSON != wordsJSON {
		t.Fatalf("ListAssetTranscriptSegments must preserve words_json, got %+v err=%v", assetSegs, err)
	}

	snap, err := store.SaveAssetTranscript(ctx, jobID, job.LeaseToken, sessID, assetID, assetSegs, now)
	if err != nil {
		t.Fatalf("SaveAssetTranscript: %v", err)
	}
	if len(snap.Segments) != 1 {
		t.Fatalf("len(snap.Segments) = %d, want 1", len(snap.Segments))
	}

	// Default list query MUST omit words_json to avoid payload/IO overhead.
	defaultSegs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(defaultSegs) != 1 || defaultSegs[0].WordsJSON != "" {
		t.Fatalf("ListTranscriptSegments must omit words_json by default, got %q", defaultSegs[0].WordsJSON)
	}

	// Opt-in query MUST return stored words_json.
	withWords, err := store.ListTranscriptSegmentsWithWords(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegmentsWithWords: %v", err)
	}
	if len(withWords) != 1 || withWords[0].WordsJSON != wordsJSON {
		t.Fatalf("ListTranscriptSegmentsWithWords = %+v, want WordsJSON=%q", withWords, wordsJSON)
	}

	// Strict contract: updating corrected_text MUST NOT mutate raw text or words_json.
	if _, err := store.SaveAssetCorrections(ctx, jobID, job.LeaseToken, sessID, assetID, map[int64]string{
		withWords[0].ID: "飞书妙记",
	}, now); err != nil {
		t.Fatalf("SaveAssetCorrections: %v", err)
	}
	afterCorr, err := store.ListTranscriptSegmentsWithWords(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegmentsWithWords after correction: %v", err)
	}
	if len(afterCorr) != 1 || afterCorr[0].Text != "飞数妙计" || afterCorr[0].CorrectedText != "飞书妙记" || afterCorr[0].WordsJSON != wordsJSON {
		t.Fatalf("correction mutated raw text or words_json: %+v", afterCorr)
	}
}
