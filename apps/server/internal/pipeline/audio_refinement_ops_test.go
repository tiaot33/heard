package pipeline

import (
	"bytes"
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestApplyAudioRefinementOpsWholeSentenceRewriteAndPureTextContrast(t *testing.T) {
	// Long garbled ASR sentence WITHOUT [Hard Speech], requiring > 32 runes and > 50% rewrite.
	raw := db.TranscriptSegment{
		ID:           10,
		SessionID:    "s1",
		AssetID:      "a1",
		Seq:          0,
		SpeakerLabel: "spk_0",
		Channel:      ChannelMixed,
		StartMs:      0,
		EndMs:        12_000,
		Text:         "昨天阿巴阿巴咕噜咕噜不知道在说什么东西全都听糊了完全乱码的一段转写内容。",
		WordsJSON:    `[{"text":"昨天","start_ms":0,"end_ms":500}]`,
		SourceRawID:  10,
	}
	rewritten := "昨天下午我们和后端团队完整评审了多模态音频精校协议、词级时间戳切分器以及并发声纹自愈状态机的落地方案。"

	// Pure-text mode MUST reject > 32 runes / > 50% whole-sentence replacement.
	appliedText, rejText := ApplySparseCorrections([]db.TranscriptSegment{raw}, []provider.CorrectionEdit{{
		Seq:  0,
		From: raw.Text,
		To:   rewritten,
	}})
	if len(appliedText) != 0 || rejText != 1 {
		t.Fatalf("pure-text mode must reject whole-sentence rewrite: applied=%+v rejected=%d", appliedText, rejText)
	}

	// Audio ops mode MUST accept whole-sentence rewrite, preserve raw Text, clear stale WordsJSON,
	// and skip hotword diff mining (>55% rewrite).
	res := ApplyAudioRefinementOps([]db.TranscriptSegment{raw}, []provider.AudioRefinementOp{{
		Seq:     0,
		Action:  provider.AudioRefinementActionRewrite,
		Text:    rewritten,
		Speaker: "spk_0",
	}}, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
	if res.Rejected != 0 || res.Rewritten != 1 || res.StructuralChanged || len(res.Segments) != 1 {
		t.Fatalf("unexpected rewrite result: %+v", res)
	}
	got := res.Segments[0]
	if got.Text != raw.Text || got.CorrectedText != rewritten || got.WordsJSON != "" ||
		got.RefinementKind != db.RefinementKindRewrite || got.StartMs != 0 || got.EndMs != 12_000 || got.SourceRawID != 10 {
		t.Fatalf("unexpected rewritten segment: %+v", got)
	}
	if len(res.HotwordDiffPairs) != 0 {
		t.Fatalf("whole-sentence rewrite should not emit hotword diff pairs: %+v", res.HotwordDiffPairs)
	}

	// Pure speaker fix (unchanged text) MUST preserve WordsJSON and leave CorrectedText empty.
	spkOnly := ApplyAudioRefinementOps([]db.TranscriptSegment{raw}, []provider.AudioRefinementOp{{
		Seq:     0,
		Action:  provider.AudioRefinementActionRewrite,
		Text:    raw.Text,
		Speaker: "spk_1",
	}}, AudioRefinementOptions{KnownSpeakers: []string{"spk_0", "spk_1"}})
	if spkOnly.Rejected != 0 || spkOnly.SpeakerFixed != 1 || spkOnly.Rewritten != 0 || !spkOnly.StructuralChanged {
		t.Fatalf("unexpected speaker-only rewrite result: %+v", spkOnly)
	}
	if spkOnly.Segments[0].SpeakerLabel != "spk_1" || spkOnly.Segments[0].CorrectedText != "" ||
		spkOnly.Segments[0].WordsJSON != raw.WordsJSON || spkOnly.Segments[0].RefinementKind != db.RefinementKindSpeakerFixed {
		t.Fatalf("speaker-only fix violated field semantics: %+v", spkOnly.Segments[0])
	}
}

func TestApplyAudioRefinementOpsDualTrackAndSingleTrackBoundaries(t *testing.T) {
	t.Run("dual_track_hard_boundaries", func(t *testing.T) {
		window := []db.TranscriptSegment{
			{ID: 1, Seq: 0, SpeakerLabel: "[我]", Channel: ChannelLeft, StartMs: 0, EndMs: 4000, Text: "我这边听得很清楚。", SourceRawID: 1},
			{ID: 2, Seq: 1, SpeakerLabel: "[我]", Channel: ChannelLeft, StartMs: 4500, EndMs: 6000, Text: "嗯咳咳", SourceRawID: 2},
			{ID: 3, Seq: 2, SpeakerLabel: "spk_0", Channel: ChannelRight, StartMs: 6500, EndMs: 12000, Text: "好的没问题我也同意这个方案。", SourceRawID: 3},
			{ID: 4, Seq: 3, SpeakerLabel: "spk_0", Channel: ChannelRight, StartMs: 12500, EndMs: 16000, Text: "右轨错标成我应该被拒。", SourceRawID: 4},
			{ID: 5, Seq: 4, SpeakerLabel: "[我]", Channel: ChannelLeft, StartMs: 16500, EndMs: 19000, Text: "左轨尝试拆句应该被拒。", SourceRawID: 5},
			{ID: 6, Seq: 5, SpeakerLabel: "[我]", Channel: ChannelLeft, StartMs: 19500, EndMs: 22000, Text: "左轨尝试改派应该被拒。", SourceRawID: 6},
		}
		ops := []provider.AudioRefinementOp{
			// Allowed: left track text-only rewrite keeping [我]
			{Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: "我这边听得非常清楚。", Speaker: "[我]"},
			// Allowed: left track short noise drop
			{Seq: 1, Action: provider.AudioRefinementActionDrop, Reason: "cough"},
			// Allowed: right track split among remote speakers (existing + spk_new_1)
			{Seq: 2, Action: provider.AudioRefinementActionSplit, Segments: []provider.AudioRefinementSplitSegment{
				{Speaker: "spk_0", Text: "好的没问题", SplitAnchor: "好的没问题"},
				{Speaker: "spk_new_1", Text: "我也同意这个方案。"},
			}},
			// Forbidden: right track rewrite -> [我]
			{Seq: 3, Action: provider.AudioRefinementActionRewrite, Text: "右轨错标成我应该被拒。", Speaker: "[我]"},
			// Forbidden: left track split
			{Seq: 4, Action: provider.AudioRefinementActionSplit, Segments: []provider.AudioRefinementSplitSegment{
				{Speaker: "[我]", Text: "左轨尝试拆句"},
				{Speaker: "spk_0", Text: "应该被拒。"},
			}},
			// Forbidden: left track reassign away from [我]
			{Seq: 5, Action: provider.AudioRefinementActionRewrite, Text: "左轨尝试改派应该被拒。", Speaker: "spk_0"},
		}
		res := ApplyAudioRefinementOps(window, ops, AudioRefinementOptions{
			DualTrack:     true,
			KnownSpeakers: []string{"[我]", "spk_0"},
		})
		if res.Rejected != 3 || res.Rewritten != 1 || res.Dropped != 1 || res.SplitSources != 1 || res.SplitSegments != 2 {
			t.Fatalf("unexpected dual-track op counts: %+v", res)
		}
		if len(res.Segments) != 6 {
			t.Fatalf("len(Segments) = %d, want 6: %+v", len(res.Segments), res.Segments)
		}
		if res.Segments[0].CorrectedText != "我这边听得非常清楚。" || res.Segments[0].SpeakerLabel != "[我]" {
			t.Fatalf("left rewrite failed: %+v", res.Segments[0])
		}
		if res.Segments[1].SpeakerLabel != "spk_0" || res.Segments[2].SpeakerLabel != "spk_1" ||
			res.Segments[1].RefinementKind != db.RefinementKindSplit || res.Segments[2].RefinementKind != db.RefinementKindSplit ||
			res.Segments[1].CorrectedText != "" || res.Segments[2].CorrectedText != "" {
			t.Fatalf("right split failed: %+v / %+v", res.Segments[1], res.Segments[2])
		}
		if res.Segments[3].SpeakerLabel != "spk_0" || res.Segments[4].SpeakerLabel != "[我]" || res.Segments[5].SpeakerLabel != "[我]" {
			t.Fatalf("rejected dual-track ops did not preserve originals: %+v", res.Segments[3:])
		}
	})

	t.Run("single_track_forbids_self_literal_and_allows_mixed_split", func(t *testing.T) {
		for _, ch := range []string{ChannelMixed, "", "mono"} {
			window := []db.TranscriptSegment{
				{ID: 1, Seq: 0, SpeakerLabel: "spk_0", Channel: ch, StartMs: 0, EndMs: 5000, Text: "我想改名成我。", SourceRawID: 1},
				{ID: 2, Seq: 1, SpeakerLabel: "spk_0", Channel: ch, StartMs: 6000, EndMs: 12000, Text: "拆成我也不行。", SourceRawID: 2},
				{ID: 3, Seq: 2, SpeakerLabel: "spk_0", Channel: ch, StartMs: 13000, EndMs: 18000, Text: "你先说好我来说。", SourceRawID: 3},
			}
			ops := []provider.AudioRefinementOp{
				{Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: "我想改名成我。", Speaker: "[我]"},
				{Seq: 1, Action: provider.AudioRefinementActionSplit, Segments: []provider.AudioRefinementSplitSegment{
					{Speaker: "[我]", Text: "拆成我"},
					{Speaker: "spk_0", Text: "也不行。"},
				}},
				{Seq: 2, Action: provider.AudioRefinementActionSplit, Segments: []provider.AudioRefinementSplitSegment{
					{Speaker: "spk_0", Text: "你先说"},
					{Speaker: "spk_1", Text: "好我来说。"},
				}},
			}
			res := ApplyAudioRefinementOps(window, ops, AudioRefinementOptions{
				DualTrack:     false,
				KnownSpeakers: []string{"spk_0", "spk_1"},
			})
			if res.Rejected != 2 || res.SplitSources != 1 || len(res.Segments) != 4 {
				t.Fatalf("channel=%q: unexpected result %+v", ch, res)
			}
			for _, seg := range res.Segments {
				if seg.SpeakerLabel == "[我]" {
					t.Fatalf("channel=%q: single-track leaked literal [我]: %+v", ch, seg)
				}
			}
		}
	})
}

func TestApplyAudioRefinementOpsCrossWindowIsolationAndAnomalyGuardrails(t *testing.T) {
	// Cross-window spk_new_1 isolation + chunk namespacing.
	w1 := []db.TranscriptSegment{
		{ID: 1, Seq: 0, SpeakerLabel: "c2_spk_0", Channel: ChannelMixed, StartMs: 0, EndMs: 4000, Text: "窗口一第一句。", SourceRawID: 1},
		{ID: 2, Seq: 1, SpeakerLabel: "c2_spk_0", Channel: ChannelMixed, StartMs: 4500, EndMs: 8000, Text: "窗口一第二句。", SourceRawID: 2},
	}
	w2 := []db.TranscriptSegment{
		{ID: 3, Seq: 2, SpeakerLabel: "c2_spk_0", Channel: ChannelMixed, StartMs: 240_000, EndMs: 245_000, Text: "窗口二第一句。", SourceRawID: 3},
	}
	known := []string{"c2_spk_0", "c2_spk_1"}
	nextNum := ComputeNextSpeakerNumber(known)
	r1 := ApplyAudioRefinementOps(w1, []provider.AudioRefinementOp{
		{Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: "窗口一第一句。", Speaker: "spk_new_1"},
		{Seq: 1, Action: provider.AudioRefinementActionRewrite, Text: "窗口一第二句。", Speaker: "spk_new_1"},
	}, AudioRefinementOptions{KnownSpeakers: known, ChunkIndex: 2, NextSpeakerNum: nextNum})
	if r1.Segments[0].SpeakerLabel != "c2_spk_2" || r1.Segments[1].SpeakerLabel != "c2_spk_2" {
		t.Fatalf("same-window spk_new_1 should share allocated label c2_spk_2: %+v", r1.Segments)
	}
	r2 := ApplyAudioRefinementOps(w2, []provider.AudioRefinementOp{
		{Seq: 2, Action: provider.AudioRefinementActionRewrite, Text: "窗口二第一句。", Speaker: "spk_new_1"},
	}, AudioRefinementOptions{KnownSpeakers: known, ChunkIndex: 2, NextSpeakerNum: r1.NextSpeakerNum})
	if r2.Segments[0].SpeakerLabel != "c2_spk_3" {
		t.Fatalf("cross-window spk_new_1 must isolate to c2_spk_3, got %q", r2.Segments[0].SpeakerLabel)
	}

	// Anomaly guardrails: single-op isolation, repetition, speed limit, free-form name,
	// control char, out-of-window seq, conflict seq, >15s drop, >40 chars drop, split bounds, tiny duration split.
	window := []db.TranscriptSegment{
		{ID: 10, Seq: 10, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 0, EndMs: 2000, Text: "正常台词需要修正。", SourceRawID: 10},
		{ID: 11, Seq: 11, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 2000, EndMs: 4000, Text: "复读测试", SourceRawID: 11},
		{ID: 12, Seq: 12, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 4000, EndMs: 6000, Text: "单字复读", SourceRawID: 12},
		{ID: 13, Seq: 13, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 6000, EndMs: 7000, Text: "超语速测试", SourceRawID: 13},
		{ID: 14, Seq: 14, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 8000, EndMs: 25000, Text: "超十五秒不能删", SourceRawID: 14},
		{ID: 15, Seq: 15, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 26000, EndMs: 30000, Text: "这段原始台词长度超过四十个有效汉字所以绝对不允许被当成短噪声幻觉直接丢弃掉一二三四五六七八九十。", SourceRawID: 15},
		{ID: 16, Seq: 16, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 31000, EndMs: 35000, Text: "同句冲突测试", SourceRawID: 16},
		{ID: 17, Seq: 17, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 36000, EndMs: 36001, Text: "一毫秒不能拆", SourceRawID: 17},
		{ID: 18, Seq: 18, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 37000, EndMs: 40000, Text: "自由人名拒收", SourceRawID: 18},
		{ID: 19, Seq: 19, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 41000, EndMs: 44000, Text: "换行控制字拒收", SourceRawID: 19},
		{ID: 20, Seq: 20, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 45000, EndMs: 50000, Text: "超过八段拆句拒收", SourceRawID: 20},
	}
	nineParts := make([]provider.AudioRefinementSplitSegment, 9)
	for i := range 9 {
		nineParts[i] = provider.AudioRefinementSplitSegment{Speaker: "spk_0", Text: "子句"}
	}
	anomalousOps := []provider.AudioRefinementOp{
		{Seq: 999, Action: provider.AudioRefinementActionDrop},                                                                       // out-of-window
		{Seq: 10, Action: provider.AudioRefinementActionRewrite, Text: "正常台词已经修正。"},                                                // VALID (must survive!)
		{Seq: 11, Action: provider.AudioRefinementActionRewrite, Text: "我们需要确认，我们需要确认，我们需要确认，我们需要确认"},                              // 6-char phrase x4
		{Seq: 12, Action: provider.AudioRefinementActionRewrite, Text: strings.Repeat("哈", 12)},                                      // single char x12
		{Seq: 13, Action: provider.AudioRefinementActionRewrite, Text: "一二三四五六七八九十甲乙丙丁戊己庚辛壬癸子丑寅卯辰巳午未申酉戌亥春夏秋冬东西南北风花雪月山川湖海天地玄黄宇宙洪荒"}, // 56 > ceil(1*15)+30=45
		{Seq: 14, Action: provider.AudioRefinementActionDrop},                                                                        // 17s > 15s
		{Seq: 15, Action: provider.AudioRefinementActionDrop},                                                                        // > 40 effective chars
		{Seq: 16, Action: provider.AudioRefinementActionRewrite, Text: "冲突一"},                                                        // conflict 1
		{Seq: 16, Action: provider.AudioRefinementActionDrop},                                                                        // conflict 2
		{Seq: 17, Action: provider.AudioRefinementActionSplit, Segments: []provider.AudioRefinementSplitSegment{                      // 1ms < 2 parts
			{Speaker: "spk_0", Text: "前半"},
			{Speaker: "spk_0", Text: "后半"},
		}},
		{Seq: 18, Action: provider.AudioRefinementActionRewrite, Text: "自由人名拒收", Speaker: "张三"},                                      // free-form name
		{Seq: 19, Action: provider.AudioRefinementActionRewrite, Text: "第一行\n第二行"},                                                   // newline
		{Seq: 20, Action: provider.AudioRefinementActionSplit, Segments: nineParts},                                                  // > 8 parts
	}
	anomRes := ApplyAudioRefinementOps(window, anomalousOps, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
	if anomRes.Rewritten != 1 || anomRes.Rejected != 12 {
		t.Fatalf("unexpected anomaly rejection summary: rewritten=%d rejected=%d (want 1, 12)", anomRes.Rewritten, anomRes.Rejected)
	}
	if anomRes.Segments[0].CorrectedText != "正常台词已经修正。" {
		t.Fatalf("valid sibling op on seq 10 was poisoned by rejected ops: %+v", anomRes.Segments[0])
	}
	for i := 1; i < len(anomRes.Segments); i++ {
		if anomRes.Segments[i].CorrectedText != "" || anomRes.Segments[i].RefinementKind != "" {
			t.Fatalf("rejected op mutated seg[%d]: %+v", i, anomRes.Segments[i])
		}
	}

	// All-drop guard: dropping every segment in an asset/window MUST be rejected.
	dropAllWindow := []db.TranscriptSegment{
		{ID: 30, Seq: 0, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 0, EndMs: 2000, Text: "短句一", SourceRawID: 30},
		{ID: 31, Seq: 1, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 2500, EndMs: 4000, Text: "短句二", SourceRawID: 31},
	}
	dropAllRes := ApplyAudioRefinementOps(dropAllWindow, []provider.AudioRefinementOp{
		{Seq: 0, Action: provider.AudioRefinementActionDrop},
		{Seq: 1, Action: provider.AudioRefinementActionDrop},
	}, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
	if len(dropAllRes.Segments) != 2 || dropAllRes.Dropped != 0 || dropAllRes.Rejected != 2 {
		t.Fatalf("all-drop guard failed: %+v", dropAllRes)
	}
}

func TestWorkerAudioRefinementMultiChunkAnchorsAndCrossWindowNewSpeakers(t *testing.T) {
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

	// Compact 6-minute Ogg Opus clip for chunk 1 (offset 10 minutes after session start).
	archiveRel := "archive/chunk1-6min.ogg"
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=360",
		"-c:a", "libopus", "-b:a", "16k", "-compression_level", "0", "-frame_duration", "60",
		archiveAbs,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
	}

	sessStart := "2026-12-31T10:00:00Z"
	chunkStart := "2026-12-31T10:10:00Z" // assetOffsetMs = 600_000
	chunkEnd := "2026-12-31T10:16:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-mc', '多Chunk时间锚点', 'meeting', 'desktop_macos', ?, ?, 960000, 'a-c1', 'done', ?, ?)
		`, sessStart, chunkEnd, sessStart, sessStart); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, chunk_index, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-c1', 's-mc', 1, 'primary', 'desktop_macos', 'mono_mixed', 'ogg_opus', 'sha-c1', 1024, ?, '{}', ?, ?, 360000, 1, 1, ?)
		`, archiveRel, chunkStart, chunkEnd, chunkStart); err != nil {
			return err
		}
		// Bucket 0: 605_000..611_000 (asset-local 5s..11s -> clip-relative 00:05.0-00:11.0)
		// Bucket 1: 850_000..857_500 (asset-local 250s..257.5s -> win.AudioStartMs=240s -> clip-relative 00:10.0-00:17.5)
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-mc', 'a-c1', 0, 'c1_spk_0', 'mixed', 605000, 611000, '窗口一第一句窗口一第二句', ?),
				('s-mc', 'a-c1', 1, 'c1_spk_0', 'mixed', 850000, 857500, '窗口二第一句窗口二第二句', ?)
		`, chunkStart, chunkStart)
		return err
	}); err != nil {
		t.Fatalf("seed multi-chunk session: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-mc", "correct", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}

	var (
		gotPrompts []string
		gotReqs    []provider.CorrectTranscriptRequest
	)
	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			gotReqs = append(gotReqs, req)
			gotPrompts = append(gotPrompts, provider.BuildCorrectUserPrompt(req))
			seq := req.Window[0].Seq
			// Both windows emit spk_new_1 -> MUST map to distinct c1_spk_1 and c1_spk_2!
			return provider.CorrectTranscriptResult{
				Ops: []provider.AudioRefinementOp{{
					Seq:    seq,
					Action: provider.AudioRefinementActionSplit,
					Segments: []provider.AudioRefinementSplitSegment{
						{Speaker: "c1_spk_0", Text: "前半句"},
						{Speaker: "spk_new_1", Text: "后半句"},
					},
				}},
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext = (%v, %v)", ok, err)
	}
	if len(gotReqs) != 2 {
		t.Fatalf("got %d windows, want 2", len(gotReqs))
	}
	if !strings.Contains(gotPrompts[0], "[seq=0 | 00:05.0-00:11.0 | c1_spk_0]:") {
		t.Fatalf("window 0 prompt missing relative anchor 00:05.0-00:11.0:\n%s", gotPrompts[0])
	}
	if gotReqs[1].AudioWindowStartMs != 240_000 || !strings.Contains(gotPrompts[1], "[seq=1 | 00:10.0-00:17.5 | c1_spk_0]:") {
		t.Fatalf("window 1 prompt missing chunk-adjusted relative anchor 00:10.0-00:17.5 (winStart=%d):\n%s", gotReqs[1].AudioWindowStartMs, gotPrompts[1])
	}

	segs, err := store.ListTranscriptSegments(ctx, "s-mc")
	if err != nil || len(segs) != 4 {
		t.Fatalf("ListTranscriptSegments = (%+v, %v)", segs, err)
	}
	if segs[1].SpeakerLabel != "c1_spk_1" || segs[3].SpeakerLabel != "c1_spk_2" {
		t.Fatalf("cross-window spk_new_1 labels collided: win0=%q win1=%q (want c1_spk_1, c1_spk_2)", segs[1].SpeakerLabel, segs[3].SpeakerLabel)
	}
}

func TestWorkerAudioRefinementAutoPartialWindowFailureAndMultiAssetRerunRollback(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	t.Run("auto_mode_partial_window_failure_persists_good_window_with_markDone_false", func(t *testing.T) {
		ctx := t.Context()
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		archiveRel := "archive/auto-5min.ogg"
		archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
		if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
			t.Fatalf("mkdir archive: %v", err)
		}
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=300",
			"-c:a", "libopus", "-b:a", "16k", "-compression_level", "0", "-frame_duration", "60",
			archiveAbs,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("ffmpeg libopus unavailable: %v (%s)", err, bytes.TrimSpace(out))
		}

		ts := "2026-12-31T10:00:00Z"
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES ('s-auto', 'Auto Partial', 'meeting', 'offline_bean', ?, ?, 300000, 'a-auto', 'queued', ?, ?)
			`, ts, ts, ts, ts); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
				VALUES ('a-auto', 's-auto', 'primary', 'offline_bean', 'mono_mixed', 'ogg_opus', 'sha-auto', 1024, ?, '{}', ?, ?, 300000, 0, 0, ?)
			`, archiveRel, ts, ts, ts); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
				VALUES ('j-auto', 's-auto', 'a-auto', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
			`, ts, ts)
			return err
		}); err != nil {
			t.Fatalf("seed auto partial: %v", err)
		}

		callNum := 0
		w, err := NewWorker(WorkerConfig{
			Store:                   store,
			DataDir:                 dataDir,
			FFmpegBin:               "ffmpeg",
			CorrectionAudioGrounded: true,
			CorrectionAudioMode:     "auto",
			ShortEpisodeMaxDuration: 0,
			ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
				return []provider.ASRSegment{
					{StartMs: 1000, EndMs: 5000, Speaker: "spk_0", Text: "第一窗听错"},
					{StartMs: 250_000, EndMs: 255_000, Speaker: "spk_0", Text: "第二窗原文"},
				}, nil
			}},
			Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
				callNum++
				if callNum == 1 {
					return provider.CorrectTranscriptResult{
						Ops: []provider.AudioRefinementOp{{
							Seq:    0,
							Action: provider.AudioRefinementActionRewrite,
							Text:   "第一窗精校成功",
						}},
					}, nil
				}
				return provider.CorrectTranscriptResult{}, errors.New("window 2 upstream 503")
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}

		if ok, err := w.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext = (%v, %v)", ok, err)
		}
		sess, _ := store.GetSession(ctx, "s-auto")
		if sess.Status != "done" {
			t.Fatalf("session status = %q, want done", sess.Status)
		}
		asset, _ := store.GetAudioAsset(ctx, "a-auto")
		if asset.CorrectionDone {
			t.Fatal("expected correction_done=false after partial window failure in auto mode")
		}
		segs, _ := store.ListTranscriptSegments(ctx, "s-auto")
		if len(segs) != 2 || segs[0].CorrectedText != "第一窗精校成功" || segs[1].CorrectedText != "" || segs[1].Text != "第二窗原文" {
			t.Fatalf("unexpected segments after partial auto failure: %+v", segs)
		}
	})

	t.Run("rerun_correct_multi_asset_second_asset_failure_rolls_back_entire_session", func(t *testing.T) {
		ctx := t.Context()
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		ing1 := ingestMonoTestWAV(t, store, dataDir, 2.0)
		// Reuse the generated WAV path for both assets of a clean 2-asset completed session.
		a1, _ := store.GetAudioAsset(ctx, ing1.AssetID)
		ts := "2026-12-31T10:00:00Z"
		ts2 := "2026-12-31T10:01:00Z"
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
				VALUES ('s-rb', 'Multi-Asset Rollback', 'meeting', 'desktop_macos', ?, ?, 120000, 'a-rb-0', 'done', ?, ?)
			`, ts, ts2, ts, ts); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, chunk_index, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
				VALUES
					('a-rb-0', 's-rb', 0, 'primary', 'desktop_macos', 'mono_mixed', 'wav', 'sha-rb-0', 1024, ?, '{}', ?, ?, 2000, 1, 1, ?),
					('a-rb-1', 's-rb', 1, 'primary', 'desktop_macos', 'mono_mixed', 'wav', 'sha-rb-1', 1024, ?, '{}', ?, ?, 2000, 1, 1, ?)
			`, a1.StoragePath, ts, ts, ts, a1.StoragePath, ts2, ts2, ts2); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, corrected_text, created_at)
				VALUES
					('s-rb', 'a-rb-0', 0, 'spk_0', 'mixed', 0, 1500, '第一段原文', '第一段旧校对', ?),
					('s-rb', 'a-rb-1', 1, 'c1_spk_0', 'mixed', 60000, 61500, '第二段原文', '第二段旧校对', ?)
			`, ts, ts2)
			return err
		}); err != nil {
			t.Fatalf("seed multi-asset rollback: %v", err)
		}

		if _, err := store.EnqueueSessionStageRerun(ctx, "s-rb", "correct", time.Now().UTC()); err != nil {
			t.Fatalf("EnqueueSessionStageRerun: %v", err)
		}

		calls := 0
		w, err := NewWorker(WorkerConfig{
			Store:                   store,
			DataDir:                 dataDir,
			SliceOnly:               true,
			FFmpegBin:               "ffmpeg",
			CorrectionAudioGrounded: true,
			CorrectionAudioMode:     "manual",
			Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
				calls++
				if calls == 1 {
					return provider.CorrectTranscriptResult{
						Ops: []provider.AudioRefinementOp{{Seq: req.Window[0].Seq, Action: provider.AudioRefinementActionRewrite, Text: "第一段新精校不应落盘"}},
					}, nil
				}
				return provider.CorrectTranscriptResult{}, errors.New("asset 1 failed")
			}},
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}

		if ok, err := w.ProcessNext(ctx); !ok || err == nil {
			t.Fatalf("ProcessNext = (%v, %v), want (true, error)", ok, err)
		}
		segs, _ := store.ListTranscriptSegments(ctx, "s-rb")
		if len(segs) != 2 || segs[0].CorrectedText != "第一段旧校对" || segs[1].CorrectedText != "第二段旧校对" {
			t.Fatalf("asset 0 was mutated despite asset 1 failure: %+v", segs)
		}
	})
}

type funcVoiceprintExtractor func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error)

func (f funcVoiceprintExtractor) Extract(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	return f(ctx, slices)
}

func (f funcVoiceprintExtractor) Health(_ context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, ModelID: "wespeaker-v1"}
}

func TestWorkerAudioRefinementIdempotentAndConcurrentVoiceprintSelfHealing(t *testing.T) {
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

	seedIng := ingestMonoTestWAV(t, store, dataDir, 10.0)
	seedAsset, _ := store.GetAudioAsset(ctx, seedIng.AssetID)

	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	// Seed a completed session with stale unconfirmed voiceprint binding ("旧错人名"),
	// a confirmed speaker ("确认嘉宾") whose label will drop to 0 turns, verified=1 & verified=0
	// embeddings, and an active in-flight voiceprint job.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES
				('spk-wrong', '旧错人名', 0, '', ?, ?),
				('spk-conf', '确认嘉宾', 0, '', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, self_participated, created_at, updated_at)
			VALUES ('s-heal', '并发声纹自愈测试', 'meeting', 'desktop_macos', ?, ?, 10000, 'a-heal', 'done', 1, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-heal', 's-heal', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', 'sha-heal', 1024, ?, '{}', ?, ?, 10000, 1, 1, ?)
		`, seedAsset.StoragePath, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-heal', 'a-heal', 0, '[我]', 'left', 0, 1500, '咳咳误录杂音', ?),
				('s-heal', 'a-heal', 1, 'spk_0', 'right', 2000, 8000, '前半句我负责后半句你来跟进。', ?),
				('s-heal', 'a-heal', 2, 'spk_vanish', 'right', 8500, 9800, '好的没问题。', ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-heal', '[我]', NULL, '我', 1500, 1, 0.15, 'dual_track', 1.0, ?, ?),
				('s-heal', 'spk_0', 'spk-wrong', '旧错人名', 6000, 1, 0.65, 'voiceprint', 0.85, '', ?),
				('s-heal', 'spk_vanish', 'spk-conf', '确认嘉宾', 1300, 1, 0.20, 'manual', 1.0, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speaker_embeddings (id, speaker_id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, sample_start_ms, sample_end_ms, created_at)
			VALUES
				('emb-unver-0', NULL, 's-heal', 'spk_0', 'desktop_macos', 'wespeaker-v1', 2, X'0000803F00000000', 4000, 0.9, 0, 2000, 6000, ?),
				('emb-ver-vanish', 'spk-conf', 's-heal', 'spk_vanish', 'desktop_macos', 'wespeaker-v1', 2, X'0000803F00000000', 4000, 0.9, 1, 8500, 9800, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed self-healing session: %v", err)
	}

	// Capture pre-refinement structural hash and enqueue/claim an in-flight voiceprint job.
	preHash, err := store.VoiceprintTranscriptHash(ctx, "s-heal")
	if err != nil {
		t.Fatalf("VoiceprintTranscriptHash: %v", err)
	}
	oldVPJobID, created, err := store.EnqueueVoiceprintJob(ctx, "s-heal", "a-heal", "queued", now)
	if err != nil || !created {
		t.Fatalf("EnqueueVoiceprintJob = (%q, %v, %v)", oldVPJobID, created, err)
	}
	oldVPClaimed, ok, err := store.ClaimNextJobOfTypes(ctx, now, 5*time.Minute, []string{"voiceprint"})
	if err != nil || !ok || oldVPClaimed.ID != oldVPJobID {
		t.Fatalf("claim old voiceprint job = (%+v, %v, %v)", oldVPClaimed, ok, err)
	}

	var (
		mu              sync.Mutex
		sumReqSnapshots []provider.SummarizeRequest
	)
	vpStub := funcVoiceprintExtractor(func(_ context.Context, _ []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		return voiceprint.ExtractResponse{ModelID: "wespeaker-v1", Dim: 2}, nil
	})

	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		Voiceprint: VoiceprintConfig{
			Enabled:   true,
			ModelID:   "wespeaker-v1",
			Extractor: vpStub,
		},
		Corrector: fakeCorrector{fn: func(_ context.Context, req provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			// Deterministic ops: drop sole left noise [我], split spk_0 into spk_0 + spk_new_1, relabel spk_vanish -> spk_0.
			return provider.CorrectTranscriptResult{
				Ops: []provider.AudioRefinementOp{
					{Seq: 0, Action: provider.AudioRefinementActionDrop, Reason: "cough"},
					{Seq: 1, Action: provider.AudioRefinementActionSplit, Segments: []provider.AudioRefinementSplitSegment{
						{Speaker: "spk_0", Text: "前半句我负责"},
						{Speaker: "spk_new_1", Text: "后半句你来跟进。"},
					}},
					{Seq: 2, Action: provider.AudioRefinementActionRewrite, Text: "好的没问题。", Speaker: "spk_0"},
				},
			}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			mu.Lock()
			sumReqSnapshots = append(sumReqSnapshots, req)
			mu.Unlock()
			return provider.SummarizeResult{
				Kind:    db.SessionKindMeeting,
				Summary: "结构精校后生成干净摘要。",
			}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Register the in-flight voiceprint job in activeJobs so we verify CancelJobLeases cancels it!
	vpCtx, vpCancel := context.WithCancelCause(ctx)
	w.registerActiveJob(oldVPClaimed.ID, oldVPClaimed.LeaseToken, "voiceprint", "", vpCancel)

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-heal", "correct", now.Add(time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #1: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_correct #1 = (%v, %v)", ok, err)
	}

	// 1. In-flight voiceprint job lease MUST be cancelled and DB status=done, stage=superseded!
	if !errors.Is(context.Cause(vpCtx), db.ErrLeaseLost) {
		t.Fatalf("in-flight voiceprint goroutine context was not cancelled with ErrLeaseLost: cause=%v", context.Cause(vpCtx))
	}
	var vpStatus, vpStage string
	_ = store.Reader().QueryRowContext(ctx, `SELECT status, stage FROM jobs WHERE id = ?`, oldVPJobID).Scan(&vpStatus, &vpStage)
	if vpStatus != "done" || vpStage != "superseded" {
		t.Fatalf("old voiceprint job = (%q, %q), want (done, superseded)", vpStatus, vpStage)
	}

	// 2. SummarizeRequest and semantic_chunks MUST NOT be polluted by old wrong speaker name "旧错人名"!
	mu.Lock()
	if len(sumReqSnapshots) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 summarize call, got %d", len(sumReqSnapshots))
	}
	sumReq := sumReqSnapshots[0]
	mu.Unlock()
	for _, line := range sumReq.Lines {
		if strings.Contains(line.Speaker, "旧错人名") {
			t.Fatalf("SummarizeRequest was polluted by stale unconfirmed voiceprint name: %+v", sumReq.Lines)
		}
	}
	chunks, _ := store.ListSemanticChunks(ctx, "s-heal")
	for _, ch := range chunks {
		if strings.Contains(ch.Text, "旧错人名") {
			t.Fatalf("semantic_chunks was polluted by stale unconfirmed voiceprint name: %q", ch.Text)
		}
	}

	// 3. Fresh voiceprint job queued; verified=1 detached (NOT deleted); confirmed spk_vanish preserved with 0 turns; self_participated refreshed to false!
	var queuedVPCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-heal' AND job_type = 'voiceprint' AND status = 'queued'`).Scan(&queuedVPCount)
	if queuedVPCount != 1 {
		t.Fatalf("expected 1 fresh queued voiceprint job, got %d", queuedVPCount)
	}
	sessAfter1, _ := store.GetSession(ctx, "s-heal")
	if sessAfter1.SelfParticipated {
		t.Fatal("expected self_participated=false after dropping sole [我] left-track noise segment")
	}
	if sessAfter1.RefinementSummaryJSON == "" {
		t.Fatal("expected non-empty refinement_summary_json")
	}
	var vanishSess sql.NullString
	if err := store.Reader().QueryRowContext(ctx, `SELECT session_id FROM speaker_embeddings WHERE id = 'emb-ver-vanish'`).Scan(&vanishSess); err != nil || vanishSess.Valid {
		t.Fatalf("verified=1 sample for spk_vanish should be detached (NULL), got (%v, %v)", vanishSess, err)
	}

	// 4. Verify stale snapshot hash blocks an older voiceprint commit if a job raced before supersede.
	raceVP, ok, err := store.ClaimNextJobOfTypes(ctx, now.Add(2*time.Second), 5*time.Minute, []string{"voiceprint"})
	if err != nil || !ok {
		t.Fatalf("claim fresh voiceprint job = (%+v, %v, %v)", raceVP, ok, err)
	}
	if err := store.CommitVoiceprintJobWithSnapshot(ctx, raceVP.ID, raceVP.LeaseToken, preHash, now.Add(2*time.Second), func(_ *sql.Tx, _ db.Session, _ string) (string, string, error) {
		t.Fatal("stale voiceprint snapshot callback must not execute")
		return "done", "", nil
	}); err != nil {
		t.Fatalf("CommitVoiceprintJobWithSnapshot(stale): %v", err)
	}
	_ = store.Reader().QueryRowContext(ctx, `SELECT status, stage FROM jobs WHERE id = ?`, raceVP.ID).Scan(&vpStatus, &vpStage)
	if vpStatus != "done" || vpStage != "stale_transcript" {
		t.Fatalf("stale snapshot commit = (%q, %q), want (done, stale_transcript)", vpStatus, vpStage)
	}

	// 5. Idempotency: run rerun_correct a second time and verify identical active transcript,
	// identical refinement_summary_json, and byte-identical raw_transcript_segments!
	rawBefore2, _ := store.ListRawSessionTranscriptSegments(ctx, "s-heal")
	segsAfter1, _ := store.ListTranscriptSegments(ctx, "s-heal")
	rawBytes1, _ := json.Marshal(rawBefore2)

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-heal", "correct", now.Add(3*time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #2: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_correct #2 = (%v, %v)", ok, err)
	}

	rawAfter2, _ := store.ListRawSessionTranscriptSegments(ctx, "s-heal")
	segsAfter2, _ := store.ListTranscriptSegments(ctx, "s-heal")
	sessAfter2, _ := store.GetSession(ctx, "s-heal")
	rawBytes2, _ := json.Marshal(rawAfter2)

	if !bytes.Equal(rawBytes1, rawBytes2) {
		t.Fatalf("raw_transcript_segments mutated across consecutive rerun_correct runs:\nbefore=%s\nafter=%s", rawBytes1, rawBytes2)
	}
	if sessAfter1.RefinementSummaryJSON != sessAfter2.RefinementSummaryJSON {
		t.Fatalf("refinement_summary_json diverged across idempotent reruns: %q vs %q", sessAfter1.RefinementSummaryJSON, sessAfter2.RefinementSummaryJSON)
	}
	if len(segsAfter1) != len(segsAfter2) {
		t.Fatalf("active segment count diverged: %d vs %d", len(segsAfter1), len(segsAfter2))
	}
	for i := range segsAfter1 {
		a, b := segsAfter1[i], segsAfter2[i]
		if a.Seq != b.Seq || a.SpeakerLabel != b.SpeakerLabel || a.Channel != b.Channel ||
			a.StartMs != b.StartMs || a.EndMs != b.EndMs || a.Text != b.Text ||
			a.CorrectedText != b.CorrectedText || a.SourceRawID != b.SourceRawID || a.RefinementKind != b.RefinementKind {
			t.Fatalf("segment[%d] diverged across consecutive rerun_correct runs:\n#1=%+v\n#2=%+v", i, a, b)
		}
	}

	// Verify spk_vanish confirmed metadata survived BOTH reruns with zeroed talk metrics.
	speakersAfter2, _ := store.ListSessionSpeakers(ctx, "s-heal")
	idxVanish := slices.IndexFunc(speakersAfter2, func(sp db.SessionSpeaker) bool { return sp.SpeakerLabel == "spk_vanish" })
	if idxVanish < 0 {
		t.Fatalf("confirmed zero-turn speaker spk_vanish lost after rerun #2: %+v", speakersAfter2)
	}
	if speakersAfter2[idxVanish].DisplayName != "确认嘉宾" || speakersAfter2[idxVanish].TurnCount != 0 || speakersAfter2[idxVanish].ConfirmedAt == "" {
		t.Fatalf("confirmed zero-turn speaker spk_vanish corrupted: %+v", speakersAfter2[idxVanish])
	}
}

func TestParseAndApplyAudioRefinementOpsMalformedIsolationAndConflict(t *testing.T) {
	window := []db.TranscriptSegment{
		{ID: 1, Seq: 0, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 0, EndMs: 5000, Text: "第一句原文。", SourceRawID: 1},
		{ID: 2, Seq: 1, SpeakerLabel: "spk_0", Channel: ChannelMixed, StartMs: 6000, EndMs: 11000, Text: "第二句原文。", SourceRawID: 2},
	}

	t.Run("bad_field_type_isolates_only_bad_op", func(t *testing.T) {
		ops, err := provider.ParseAudioRefinementOpsJSON(`{"ops":[{"seq":0,"action":"rewrite","text":"合法精校"},{"seq":1,"action":"rewrite","text":123}]}`)
		if err != nil {
			t.Fatalf("ParseAudioRefinementOpsJSON must isolate malformed item instead of failing window: %v", err)
		}
		res := ApplyAudioRefinementOps(window, ops, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
		if res.Rewritten != 1 || res.Rejected != 1 {
			t.Fatalf("got rewritten=%d rejected=%d, want 1, 1", res.Rewritten, res.Rejected)
		}
		if res.Segments[0].CorrectedText != "合法精校" || res.Segments[1].CorrectedText != "" {
			t.Fatalf("unexpected segments: %+v", res.Segments)
		}
	})

	t.Run("conflicting_unknown_action_rejects_both_same_seq_ops", func(t *testing.T) {
		ops, err := provider.ParseAudioRefinementOpsJSON(`{"ops":[{"seq":0,"action":"rewrite","text":"不应落盘的冲突修订"},{"seq":0,"action":"merge"}]}`)
		if err != nil {
			t.Fatalf("ParseAudioRefinementOpsJSON: %v", err)
		}
		res := ApplyAudioRefinementOps(window, ops, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
		if res.Rewritten != 0 || res.Rejected != 2 {
			t.Fatalf("conflicting unknown action must reject both ops: rewritten=%d rejected=%d", res.Rewritten, res.Rejected)
		}
		if res.Segments[0].CorrectedText != "" {
			t.Fatalf("conflicting seq 0 should remain untouched, got %+v", res.Segments[0])
		}
	})

	t.Run("conflicting_malformed_op_rejects_both_same_seq_ops", func(t *testing.T) {
		ops, err := provider.ParseAudioRefinementOpsJSON(`{"ops":[{"seq":0,"action":"rewrite","text":"不应落盘"},{"seq":0,"action":"rewrite","text":123}]}`)
		if err != nil {
			t.Fatalf("ParseAudioRefinementOpsJSON: %v", err)
		}
		res := ApplyAudioRefinementOps(window, ops, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
		if res.Rewritten != 0 || res.Rejected != 2 || res.Segments[0].CorrectedText != "" {
			t.Fatalf("conflicting malformed op must reject both ops: %+v", res)
		}
	})
}

func TestApplyAudioRefinementOpsLongPhraseRepetition(t *testing.T) {
	// 78-char unique sentence repeated 4 times consecutively (312 chars) inside a 60s segment
	// (well under 60*15+30 = 930 speed limit) MUST still be rejected by repetition detection.
	longPhrase := "今天下午我们针对多模态音频精校协议中的词级时间戳对齐逻辑以及并发声纹任务防竞态切换状态机进行了全面详细的架构评审与边界条件核对并确认最终实施细节"
	if got := effectiveRuneCount(longPhrase); got <= 64 {
		t.Fatalf("test setup error: phrase effective runes = %d, want > 64", got)
	}
	seg := db.TranscriptSegment{
		ID: 1, Seq: 0, SpeakerLabel: "spk_0", Channel: ChannelMixed,
		StartMs: 0, EndMs: 60_000, Text: "原始长句。", SourceRawID: 1,
	}

	// 4 consecutive repeats -> REJECTED.
	fourRepeats := strings.Repeat(longPhrase+"，", 4)
	resReject := ApplyAudioRefinementOps([]db.TranscriptSegment{seg}, []provider.AudioRefinementOp{{
		Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: fourRepeats,
	}}, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
	if resReject.Rewritten != 0 || resReject.Rejected != 1 || resReject.Segments[0].CorrectedText != "" {
		t.Fatalf("expected 78-char phrase x4 to be rejected, got rewritten=%d rejected=%d", resReject.Rewritten, resReject.Rejected)
	}

	// 3 consecutive repeats (below threshold 4) -> ACCEPTED.
	threeRepeats := strings.Repeat(longPhrase+"，", 3)
	resAccept := ApplyAudioRefinementOps([]db.TranscriptSegment{seg}, []provider.AudioRefinementOp{{
		Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: threeRepeats,
	}}, AudioRefinementOptions{KnownSpeakers: []string{"spk_0"}})
	if resAccept.Rewritten != 1 || resAccept.Rejected != 0 {
		t.Fatalf("expected 78-char phrase x3 to be accepted, got rewritten=%d rejected=%d", resAccept.Rewritten, resAccept.Rejected)
	}
}

func TestWorkerAudioRefinementNewSpeakerDoesNotReuseConfirmedLabel(t *testing.T) {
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

	seedIng := ingestMonoTestWAV(t, store, dataDir, 8.0)
	seedAsset, _ := store.GetAudioAsset(ctx, seedIng.AssetID)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-conf-reuse', '确认标签不复用', 'meeting', 'offline_bean', ?, ?, 8000, 'a-conf-reuse', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-conf-reuse', 's-conf-reuse', 'primary', 'offline_bean', 'mono_mixed', 'wav', 'sha-conf-reuse', 1024, ?, '{}', ?, ?, 8000, 1, 1, ?)
		`, seedAsset.StoragePath, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s-conf-reuse', 'a-conf-reuse', 0, 'spk_0', 'mixed', 0, 7500, '主持人开场新嘉宾乙先发言嘉宾甲后发言', ?)
		`, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	runNum := 0
	var lastSumReq provider.SummarizeRequest
	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		Corrector: fakeCorrector{fn: func(_ context.Context, _ provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			runNum++
			if runNum == 1 {
				// Run 1 splits spk_0 into spk_0 + spk_new_1 (-> spk_1).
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
			// Run 2 detects an earlier guest B (spk_new_1) and guest A (spk_new_2).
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
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			lastSumReq = req
			return provider.SummarizeResult{Kind: db.SessionKindMeeting, Summary: "摘要"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Run 1.
	if _, err := store.EnqueueSessionStageRerun(ctx, "s-conf-reuse", "correct", now.Add(time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #1: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext #1 = (%v, %v)", ok, err)
	}

	// User confirms spk_1 as "已确认嘉宾甲".
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES ('spk-guest-a', '已确认嘉宾甲', 0, '', ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE session_speakers
			SET speaker_id = 'spk-guest-a', display_name = '已确认嘉宾甲', resolution_source = 'manual', confidence = 1.0, confirmed_at = ?
			WHERE session_id = 's-conf-reuse' AND speaker_label = 'spk_1'
		`, nowStr)
		return err
	}); err != nil {
		t.Fatalf("confirm spk_1: %v", err)
	}

	// Run 2: new spk_new_1 MUST NOT reuse confirmed spk_1!
	if _, err := store.EnqueueSessionStageRerun(ctx, "s-conf-reuse", "correct", now.Add(2*time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #2: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext #2 = (%v, %v)", ok, err)
	}

	segs, err := store.ListTranscriptSegments(ctx, "s-conf-reuse")
	if err != nil || len(segs) != 3 {
		t.Fatalf("ListTranscriptSegments = (%+v, %v)", segs, err)
	}
	if segs[1].SpeakerLabel == "spk_1" || segs[2].SpeakerLabel == "spk_1" {
		t.Fatalf("new spk_new_* reused human-confirmed spk_1: %+v", segs)
	}
	if segs[1].SpeakerLabel != "spk_2" || segs[2].SpeakerLabel != "spk_3" {
		t.Fatalf("expected fresh non-colliding labels spk_2/spk_3, got %q/%q", segs[1].SpeakerLabel, segs[2].SpeakerLabel)
	}
	for _, line := range lastSumReq.Lines {
		if strings.Contains(line.Speaker, "已确认嘉宾甲") {
			t.Fatalf("new guest erroneously inherited confirmed name in summary: %+v", lastSumReq.Lines)
		}
	}
	speakers, _ := store.ListSessionSpeakers(ctx, "s-conf-reuse")
	idxConf := slices.IndexFunc(speakers, func(sp db.SessionSpeaker) bool { return sp.SpeakerLabel == "spk_1" })
	if idxConf < 0 || speakers[idxConf].DisplayName != "已确认嘉宾甲" || speakers[idxConf].TurnCount != 0 || speakers[idxConf].ConfirmedAt == "" {
		t.Fatalf("confirmed spk_1 should be preserved with 0 turns: %+v", speakers)
	}
}

func TestWorkerAudioRefinementRewriteOnlyStaleTranscriptHandoff(t *testing.T) {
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

	seedIng := ingestMonoTestWAV(t, store, dataDir, 5.0)
	seedAsset, _ := store.GetAudioAsset(ctx, seedIng.AssetID)
	now := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-handoff', 'Rewrite Handoff', 'meeting', 'offline_bean', ?, ?, 5000, 'a-handoff', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, asr_done, correction_done, created_at)
			VALUES ('a-handoff', 's-handoff', 'primary', 'offline_bean', 'mono_mixed', 'wav', 'sha-handoff', 1024, ?, '{}', ?, ?, 5000, 1, 1, ?)
		`, seedAsset.StoragePath, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s-handoff', 'a-handoff', 0, 'spk_0', 'mixed', 0, 4000, '我们在飞书秒记讨论。', ?)
		`, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	preHash, err := store.VoiceprintTranscriptHash(ctx, "s-handoff")
	if err != nil {
		t.Fatalf("VoiceprintTranscriptHash: %v", err)
	}
	oldVPID, created, err := store.EnqueueVoiceprintJob(ctx, "s-handoff", "a-handoff", "queued", now)
	if err != nil || !created {
		t.Fatalf("EnqueueVoiceprintJob = (%q, %v, %v)", oldVPID, created, err)
	}
	oldVP, ok, err := store.ClaimNextJobOfTypes(ctx, now, 5*time.Minute, []string{"voiceprint"})
	if err != nil || !ok || oldVP.ID != oldVPID {
		t.Fatalf("claim old voiceprint = (%+v, %v, %v)", oldVP, ok, err)
	}

	vpStub := funcVoiceprintExtractor(func(_ context.Context, _ []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		return voiceprint.ExtractResponse{ModelID: "wespeaker-v1", Dim: 2}, nil
	})
	raceCommitted := false
	w, err := NewWorker(WorkerConfig{
		Store:                   store,
		DataDir:                 dataDir,
		SliceOnly:               true,
		FFmpegBin:               "ffmpeg",
		CorrectionAudioGrounded: true,
		CorrectionAudioMode:     "manual",
		Voiceprint: VoiceprintConfig{
			Enabled:   true,
			ModelID:   "wespeaker-v1",
			Extractor: vpStub,
		},
		Corrector: fakeCorrector{fn: func(_ context.Context, _ provider.CorrectTranscriptRequest) (provider.CorrectTranscriptResult, error) {
			// Pure text rewrite (no structural change), which still replaces rows & changes segment IDs.
			return provider.CorrectTranscriptResult{
				Ops: []provider.AudioRefinementOp{{
					Seq: 0, Action: provider.AudioRefinementActionRewrite, Text: "我们在飞书妙记讨论。",
				}},
			}, nil
		}},
		LLM: fakeLLM{fn: func(callCtx context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			// Simulate the in-flight voiceprint job committing right between
			// ReplaceSessionAssetsRefinedSegments and CompletePipelineJobWithResult.
			if !raceCommitted {
				raceCommitted = true
				if cErr := store.CommitVoiceprintJobWithSnapshot(callCtx, oldVP.ID, oldVP.LeaseToken, preHash, now.Add(2*time.Second), func(_ *sql.Tx, _ db.Session, _ string) (string, string, error) {
					return "done", "", nil
				}); cErr != nil {
					t.Errorf("in-flight voiceprint commit during summarize: %v", cErr)
				}
			}
			return provider.SummarizeResult{Kind: db.SessionKindMeeting, Summary: "校对后摘要"}, nil
		}},
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-handoff", "correct", now.Add(time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #1: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext #1 = (%v, %v)", ok, err)
	}

	var oldStatus, oldStage string
	_ = store.Reader().QueryRowContext(ctx, `SELECT status, stage FROM jobs WHERE id = ?`, oldVP.ID).Scan(&oldStatus, &oldStage)
	if oldStatus != "done" || oldStage != "stale_transcript" {
		t.Fatalf("old voiceprint job = (%q, %q), want (done, stale_transcript)", oldStatus, oldStage)
	}

	var activeSucc int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-handoff' AND job_type = 'voiceprint' AND status IN ('queued', 'processing')`).Scan(&activeSucc)
	if activeSucc != 1 {
		t.Fatalf("expected 1 successor voiceprint job after stale_transcript handoff, got %d", activeSucc)
	}

	// Mark the successor voiceprint job as completed (done/done); a subsequent rewrite-only
	// rerun MUST NOT redundantly enqueue another voiceprint job.
	succVP, ok, err := store.ClaimNextJobOfTypes(ctx, now.Add(3*time.Second), 5*time.Minute, []string{"voiceprint"})
	if err != nil || !ok {
		t.Fatalf("claim successor voiceprint = (%+v, %v, %v)", succVP, ok, err)
	}
	if err := store.CompleteVoiceprintJob(ctx, succVP.ID, succVP.LeaseToken, "done", now.Add(4*time.Second)); err != nil {
		t.Fatalf("CompleteVoiceprintJob: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-handoff", "correct", now.Add(5*time.Second)); err != nil {
		t.Fatalf("EnqueueSessionStageRerun #2: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext #2 = (%v, %v)", ok, err)
	}
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-handoff' AND job_type = 'voiceprint' AND status IN ('queued', 'processing')`).Scan(&activeSucc)
	if activeSucc != 0 {
		t.Fatalf("rewrite-only rerun after completed voiceprint should not redundantly enqueue, got %d active jobs", activeSucc)
	}
}
