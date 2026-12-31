package service

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

type funcTestCorrector func(ctx context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error)

func (f funcTestCorrector) CorrectTranscript(ctx context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
	return f(ctx, req)
}

type funcTestLLM func(ctx context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error)

func (f funcTestLLM) Summarize(ctx context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
	return f(ctx, req)
}

func TestAudioRefinementConcurrentConfirmDuringLLMCallDoesNotHijackConfirmedLabel(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	svc, store, dataDir := setupServiceTest(t)

	archiveRel := "archive/confirm-race.wav"
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=8",
		archiveAbs,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test wav: %v (%s)", err, string(out))
	}

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-race-conf', '并发确认防抢占', 'meeting', 'offline_bean', ?, ?, 8000, 'a-race-conf', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-race-conf', 's-race-conf', 'primary', 'offline_bean', 'mono_mixed', 'wav', 'sha-race-conf', 1024, ?, '{}', ?, ?, 8000, 1, 1, ?)
		`, archiveRel, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s-race-conf', 'a-race-conf', 0, 'spk_0', 'mixed', 0, 7500, '主持人开场新嘉宾乙先发言嘉宾甲后发言', ?)
		`, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	runNum := 0
	var lastSumReq provider.SummarizeRequest
	w, err := pipeline.NewWorker(pipeline.WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		Corrector: funcTestCorrector(func(callCtx context.Context, _ provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			runNum++
			if runNum == 1 {
				// Run 1 splits spk_0 -> spk_0 + spk_new_1 (minted as spk_1, initially unconfirmed).
				return provider.CorrectTranscriptResult{
					Ops: []provider.AudioRefinementOp{{
						Seq: 0, Action: provider.AudioRefinementActionSplit,
						Segments: []provider.AudioRefinementSplitSegment{
							{Speaker: "spk_0", Text: "主持人开场"},
							{Speaker: "spk_new_1", Text: "嘉宾甲后发言"},
						},
					}},
				}, nil
			}
			// During Run 2's in-flight LLM call, the user confirms the old transcript's spk_1
			// as "已确认嘉宾甲" via the real Service.RenameSessionSpeaker API!
			if _, err := svc.RenameSessionSpeaker(callCtx, "s-race-conf", "spk_1", "已确认嘉宾甲"); err != nil {
				return provider.CorrectTranscriptResult{}, err
			}
			// Model output introduces an earlier guest B (spk_new_1) and guest A (spk_new_2).
			return provider.CorrectTranscriptResult{
				Ops: []provider.AudioRefinementOp{{
					Seq: 0, Action: provider.AudioRefinementActionSplit,
					Segments: []provider.AudioRefinementSplitSegment{
						{Speaker: "spk_0", Text: "主持人开场"},
						{Speaker: "spk_new_1", Text: "新嘉宾乙先发言"},
						{Speaker: "spk_new_2", Text: "嘉宾甲后发言"},
					},
				}},
			}, nil
		}),
		LLM: funcTestLLM(func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			lastSumReq = req
			return provider.SummarizeResult{Kind: db.SessionKindMeeting, Summary: "摘要"}, nil
		}),
	})
	if err != nil {
		t.Fatalf("pipeline.NewWorker: %v", err)
	}

	// Run 1: mints spk_1 (unconfirmed).
	if _, err := store.EnqueueSessionStageRerun(ctx, "s-race-conf", "correct", now.Add(time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #1: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext #1 = (%v, %v)", ok, err)
	}

	// Run 2: user confirms spk_1 WHILE Run 2 is waiting on the cloud model!
	if _, err := store.EnqueueSessionStageRerun(ctx, "s-race-conf", "correct", now.Add(2*time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #2: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext #2 = (%v, %v)", ok, err)
	}

	segs, err := store.ListTranscriptSegments(ctx, "s-race-conf")
	if err != nil || len(segs) != 3 {
		t.Fatalf("ListTranscriptSegments = (%+v, %v)", segs, err)
	}
	// Newly minted guest B (spk_new_1) MUST NOT hijack concurrently confirmed spk_1!
	if segs[1].SpeakerLabel == "spk_1" || segs[2].SpeakerLabel == "spk_1" {
		t.Fatalf("concurrently confirmed spk_1 was hijacked by new speakers: %+v", segs)
	}
	if segs[1].SpeakerLabel == segs[2].SpeakerLabel {
		t.Fatalf("guest B and guest A collided on label %q", segs[1].SpeakerLabel)
	}
	for _, line := range lastSumReq.Lines {
		if strings.Contains(line.Speaker, "已确认嘉宾甲") {
			t.Fatalf("summary line erroneously attributed new guest to concurrently confirmed speaker: %+v", lastSumReq.Lines)
		}
	}
	chunks, _ := store.ListSemanticChunks(ctx, "s-race-conf")
	for _, ch := range chunks {
		if strings.Contains(ch.Text, "已确认嘉宾甲") {
			t.Fatalf("semantic chunk erroneously attributed new guest to concurrently confirmed speaker: %q", ch.Text)
		}
	}
	speakers, _ := store.ListSessionSpeakers(ctx, "s-race-conf")
	idxConf := slices.IndexFunc(speakers, func(sp db.SessionSpeaker) bool { return sp.SpeakerLabel == "spk_1" })
	if idxConf < 0 || speakers[idxConf].DisplayName != "已确认嘉宾甲" || speakers[idxConf].TurnCount != 0 || speakers[idxConf].ConfirmedAt == "" {
		t.Fatalf("concurrently confirmed spk_1 metadata not preserved with 0 turns: %+v", speakers)
	}
}
