package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/stats"
)

type stubDualEchoASR struct {
	left  []provider.ASRSegment
	right []provider.ASRSegment
}

func (s *stubDualEchoASR) Transcribe(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
	if filepath.Base(req.AudioPath) == "left.ogg" {
		return s.left, nil
	}
	return s.right, nil
}

func TestWorkerDualTrackEchoDedupPersistsMetricsAndPreservesOriginalAudio(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	archiveRel := "archive/2026/12/dual-echo-test.ogg"
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}

	genCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=48000:d=8",
		"-f", "lavfi", "-i", "sine=f=660:r=48000:d=8",
		"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
		"-map", "[a]",
		"-c:a", "libopus", "-b:a", "48k",
		archiveAbs,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate stereo ogg: %v (%s)", err, string(out))
	}

	origBytes, err := os.ReadFile(archiveAbs)
	if err != nil {
		t.Fatalf("read original ogg: %v", err)
	}
	origSum := sha256.Sum256(origBytes)
	origSHA := hex.EncodeToString(origSum[:])

	now := db.FormatTimestamp(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	sessID := "sess-echo-1"
	assetID := "asset-echo-1"
	jobID := "job-echo-1"

	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES (?, '外放会议测试', 'desktop_macos', 'tencent_meeting', ?, ?, 30000, ?, 'queued', ?, ?)
	`, sessID, now, now, assetID, now, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, role, source_type, source_app, channel_layout, sample_rate_hz, codec,
			started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at
		) VALUES (?, ?, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 48000, 'ogg_opus', ?, ?, 30000, ?, ?, ?, ?, '{}', ?)
	`, assetID, sessID, now, now, origSHA, origSHA, len(origBytes), archiveRel, now); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES (?, ?, ?, 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, jobID, sessID, assetID, now, now); err != nil {
		t.Fatalf("insert job: %v", err)
	}

	asr := &stubDualEchoASR{
		right: []provider.ASRSegment{
			{StartMs: 1000, EndMs: 6000, Speaker: "SPEAKER_00", Text: "大家先看一下今天的核心议程和上线时间节点。", Confidence: 0.95},
			{StartMs: 7000, EndMs: 12000, Speaker: "SPEAKER_01", Text: "服务端磁盘瘦身和热备份接口已经进入联调阶段。", Confidence: 0.94},
			{StartMs: 14000, EndMs: 19000, Speaker: "SPEAKER_00", Text: "请客户端团队同步接入任务状态里的回声提示字段。", Confidence: 0.95},
		},
		left: []provider.ASRSegment{
			// 3 echoed remote utterances with acoustic lag -> must be removed
			{StartMs: 1250, EndMs: 6200, Text: "大家先看一下今天的核心议程和上线时间节点", Confidence: 0.85},
			{StartMs: 7300, EndMs: 12200, Text: "服务端磁盘瘦身和热备份接口已经进入联调阶段", Confidence: 0.86},
			// Real overlapping user speech (different content) -> must be preserved!
			{StartMs: 8000, EndMs: 10000, Text: "我这边补充说明，音频归档原件绝对不会被修改。", Confidence: 0.96},
			{StartMs: 14200, EndMs: 19200, Text: "请客户端团队同步接入任务状态里的回声提示字段", Confidence: 0.88},
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Store:   store,
		DataDir: dataDir,
		ASR:     asr,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}

	// 1. Transcript must have 3 right + 1 real left = 4 segments (3 echoed left segments removed).
	segs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 4 {
		t.Fatalf("len(segs) = %d, want 4 (segs=%+v)", len(segs), segs)
	}
	leftCount := 0
	for _, seg := range segs {
		if seg.Channel == ChannelLeft {
			leftCount++
			if seg.Text != "我这边补充说明，音频归档原件绝对不会被修改。" {
				t.Fatalf("unexpected remaining left segment: %q", seg.Text)
			}
		}
	}
	if leftCount != 1 {
		t.Fatalf("remaining left segments = %d, want 1", leftCount)
	}

	// 2. SelfTalkRatio must NOT be inflated by echoed remote speech:
	// real self = 2000ms (8000..10000), remote = 15000ms -> self ratio = 2000 / 17000 ≈ 0.1176
	sess, err := store.GetSession(ctx, sessID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	var st stats.SessionStats
	if err := json.Unmarshal([]byte(sess.StatsJSON), &st); err != nil {
		t.Fatalf("unmarshal stats_json: %v", err)
	}
	if st.SelfTalkMs != 2000 {
		t.Fatalf("SelfTalkMs = %d, want 2000 (echo must not inflate self talk)", st.SelfTalkMs)
	}
	if st.SelfTalkRatio > 0.15 {
		t.Fatalf("SelfTalkRatio = %.4f, want < 0.15", st.SelfTalkRatio)
	}

	// 3. Echo metrics persisted on session AND exposed via GetJob.
	flags, err := store.GetSessionQualityFlags(ctx, sessID)
	if err != nil {
		t.Fatalf("GetSessionQualityFlags: %v", err)
	}
	if !flags.EchoDetected || flags.EchoSegmentsRemoved != 3 || flags.EchoBleedRatio < 0.74 || flags.EchoBleedRatio > 0.76 {
		t.Fatalf("unexpected session quality flags: %+v", flags)
	}

	job, err := store.GetJob(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if !job.EchoDetected || job.EchoSegmentsRemoved != 3 || job.EchoBleedRatio < 0.74 {
		t.Fatalf("expected job response to expose echo metrics, got %+v", job)
	}

	// 4. Original archived .ogg file must be byte-for-byte untouched!
	afterBytes, err := os.ReadFile(archiveAbs)
	if err != nil {
		t.Fatalf("re-read original ogg: %v", err)
	}
	if !bytes.Equal(origBytes, afterBytes) {
		t.Fatal("archived original audio file was altered during echo dedup")
	}
}

func TestWorkerDualTrackResumeAfterBothTracksCheckpointedRunsEchoDedup(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	archiveRel := "archive/2026/12/dual-resume-echo.ogg"
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	genCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=48000:d=4",
		"-f", "lavfi", "-i", "sine=f=660:r=48000:d=4",
		"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
		"-map", "[a]",
		"-c:a", "libopus", "-b:a", "48k",
		archiveAbs,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("generate stereo ogg: %v (%s)", err, string(out))
	}
	rawBytes, err := os.ReadFile(archiveAbs)
	if err != nil {
		t.Fatalf("read ogg: %v", err)
	}
	sum := sha256.Sum256(rawBytes)
	shaHex := hex.EncodeToString(sum[:])

	now := db.FormatTimestamp(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
	sessID := "sess-resume-echo"
	assetID := "asset-resume-echo"
	jobID := "job-resume-echo"

	// Simulate crash AFTER both tracks were checkpointed (asr_tracks_done='left,right')
	// while asr_done is still 0 (before echo dedup & final commit).
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES (?, '续跑回声去重测试', 'desktop_macos', 'tencent_meeting', ?, ?, 20000, ?, 'queued', ?, ?)
	`, sessID, now, now, assetID, now, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, role, source_type, source_app, channel_layout, sample_rate_hz, codec,
			started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json,
			asr_done, asr_tracks_done, created_at
		) VALUES (?, ?, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 48000, 'ogg_opus', ?, ?, 20000, ?, ?, ?, ?, '{}', 0, 'left,right', ?)
	`, assetID, sessID, now, now, shaHex, shaHex, len(rawBytes), archiveRel, now); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
		VALUES
			(?, ?, 0, 'spk_0', 'right', 1000, 5000, '大家先看一下今天的核心议程和上线时间节点。', 0.95, ?),
			(?, ?, 1, '[我]', 'left', 1200, 5200, '大家先看一下今天的核心议程和上线时间节点。', 0.85, ?),
			(?, ?, 2, 'spk_1', 'right', 6000, 10000, '服务端磁盘瘦身和热备份接口已经进入联调阶段。', 0.95, ?),
			(?, ?, 3, '[我]', 'left', 6200, 10200, '服务端磁盘瘦身和热备份接口已经进入联调阶段。', 0.85, ?),
			(?, ?, 4, 'spk_0', 'right', 12000, 16000, '请客户端团队同步接入任务状态里的回声提示字段。', 0.95, ?),
			(?, ?, 5, '[我]', 'left', 12200, 16200, '请客户端团队同步接入任务状态里的回声提示字段。', 0.85, ?)
	`, sessID, assetID, now, sessID, assetID, now, sessID, assetID, now, sessID, assetID, now, sessID, assetID, now, sessID, assetID, now); err != nil {
		t.Fatalf("seed checkpointed segments: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES (?, ?, ?, 'transcribe', 'queued', 'transcribing', 1, 3, ?, ?)
	`, jobID, sessID, assetID, now, now); err != nil {
		t.Fatalf("insert job: %v", err)
	}

	var asrCalls atomic.Int32
	countingASR := &countingDualASR{calls: &asrCalls}
	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                countingASR,
		SerializeDualTrack: true,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	processed, err := worker.ProcessNext(ctx)
	if err != nil || !processed {
		t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", processed, err)
	}
	if got := asrCalls.Load(); got != 0 {
		t.Fatalf("expected 0 ASR calls when resuming with both tracks checkpointed, got %d", got)
	}

	segs, err := store.ListTranscriptSegments(ctx, sessID)
	if err != nil {
		t.Fatalf("ListTranscriptSegments: %v", err)
	}
	if len(segs) != 3 {
		t.Fatalf("expected 3 right segments after echo dedup on resume, got %d (%+v)", len(segs), segs)
	}
	flags, err := store.GetSessionQualityFlags(ctx, sessID)
	if err != nil {
		t.Fatalf("GetSessionQualityFlags: %v", err)
	}
	if !flags.EchoDetected || flags.EchoSegmentsRemoved != 3 {
		t.Fatalf("unexpected echo flags after checkpoint resume: %+v", flags)
	}
}

type countingDualASR struct {
	calls *atomic.Int32
}

func (c *countingDualASR) Transcribe(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
	c.calls.Add(1)
	return nil, nil
}

func TestWorkerDualTrackMultiChunkOutOfOrderEchoMetricsPreserved(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	makeStereo := func(rel string) (string, int) {
		t.Helper()
		abs := filepath.Join(dataDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", "sine=f=440:r=48000:d=4",
			"-f", "lavfi", "-i", "sine=f=660:r=48000:d=4",
			"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
			"-map", "[a]",
			"-c:a", "libopus", "-b:a", "48k",
			abs,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %s: %v (%s)", rel, err, string(out))
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:]), len(b)
	}

	sha0, sz0 := makeStereo("archive/2026/12/chunk0.ogg")
	sha1, sz1 := makeStereo("archive/2026/12/chunk1.ogg")

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(30 * time.Second)
	t2 := t0.Add(60 * time.Second)
	s0, s1, s2 := db.FormatTimestamp(t0), db.FormatTimestamp(t1), db.FormatTimestamp(t2)

	sessID := "sess-ooo-echo"
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		VALUES (?, '乱序多片回声测试', 'desktop_macos', 'tencent_meeting', ?, ?, 60000, 'asset-c0', 'queued', ?, ?)
	`, sessID, s0, s2, s0, s0); err != nil {
		t.Fatalf("insert session: %v", err)
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO audio_assets (
			id, session_id, chunk_index, is_final_chunk, role, source_type, source_app, channel_layout, sample_rate_hz, codec,
			started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at
		) VALUES
			('asset-c0', ?, 0, 0, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 48000, 'ogg_opus', ?, ?, 30000, ?, ?, ?, 'archive/2026/12/chunk0.ogg', '{}', ?),
			('asset-c1', ?, 1, 1, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 48000, 'ogg_opus', ?, ?, 30000, ?, ?, ?, 'archive/2026/12/chunk1.ogg', '{}', ?)
	`, sessID, s0, s1, sha0, sha0, sz0, s0, sessID, s1, s2, sha1, sha1, sz1, s1); err != nil {
		t.Fatalf("insert assets: %v", err)
	}

	// Enqueue chunk 1 FIRST (earlier created_at) so it completes BEFORE chunk 0!
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
		VALUES
			('job-c1', ?, 'asset-c1', 'transcribe', 'queued', 'ingested', 0, 3, ?, ?),
			('job-c0', ?, 'asset-c0', 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
	`, sessID, s0, s0, sessID, s1, s1); err != nil {
		t.Fatalf("insert jobs: %v", err)
	}

	var callNum atomic.Int32
	asr := &sequencedDualASR{
		onTranscribe: func(isLeft bool) []provider.ASRSegment {
			// First two calls belong to job-c1 (severe echo); next two calls belong to job-c0 (clean).
			n := callNum.Add(1)
			if n <= 2 {
				if isLeft {
					return []provider.ASRSegment{
						{StartMs: 1200, EndMs: 5200, Text: "大家先看一下今天的核心议程和上线时间节点"},
						{StartMs: 6200, EndMs: 10200, Text: "服务端磁盘瘦身和热备份接口已经进入联调阶段"},
						{StartMs: 12200, EndMs: 16200, Text: "请客户端团队同步接入任务状态里的回声提示字段"},
					}
				}
				return []provider.ASRSegment{
					{StartMs: 1000, EndMs: 5000, Speaker: "spk_0", Text: "大家先看一下今天的核心议程和上线时间节点。"},
					{StartMs: 6000, EndMs: 10000, Speaker: "spk_1", Text: "服务端磁盘瘦身和热备份接口已经进入联调阶段。"},
					{StartMs: 12000, EndMs: 16000, Speaker: "spk_0", Text: "请客户端团队同步接入任务状态里的回声提示字段。"},
				}
			}
			if isLeft {
				return []provider.ASRSegment{
					{StartMs: 1000, EndMs: 4000, Text: "大家好，我们先开始今天的周会同步。"},
				}
			}
			return []provider.ASRSegment{
				{StartMs: 5000, EndMs: 9000, Speaker: "spk_0", Text: "好的，我现在共享屏幕介绍一下架构。"},
			}
		},
	}

	worker, err := NewWorker(WorkerConfig{
		Store:              store,
		DataDir:            dataDir,
		ASR:                asr,
		SerializeDualTrack: true,
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	for i := range 2 {
		processed, err := worker.ProcessNext(ctx)
		if err != nil || !processed {
			t.Fatalf("ProcessNext #%d = (%v, %v), want (true, nil)", i+1, processed, err)
		}
	}

	// Chunk 0 finished AFTER chunk 1 with zero echo, but session MUST still report chunk 1's severe echo!
	flags, err := store.GetSessionQualityFlags(ctx, sessID)
	if err != nil {
		t.Fatalf("GetSessionQualityFlags: %v", err)
	}
	if !flags.EchoDetected || flags.EchoSegmentsRemoved != 3 || flags.EchoBleedRatio < 0.99 {
		t.Fatalf("chunk 0 wiped chunk 1 echo metrics: %+v", flags)
	}
}

type sequencedDualASR struct {
	onTranscribe func(isLeft bool) []provider.ASRSegment
}

func (s *sequencedDualASR) Transcribe(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
	return s.onTranscribe(filepath.Base(req.AudioPath) == "left.ogg"), nil
}
