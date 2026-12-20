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
