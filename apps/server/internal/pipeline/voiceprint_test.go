package pipeline

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

type stubVPExtractor struct {
	mu      sync.Mutex
	modelID string
	vectors map[string][]float32
	err     error
	calls   [][]voiceprint.SliceInput
}

func (s *stubVPExtractor) Extract(_ context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]voiceprint.SliceInput, len(slices))
	copy(copied, slices)
	s.calls = append(s.calls, copied)
	if s.err != nil {
		return voiceprint.ExtractResponse{}, s.err
	}
	results := make([]voiceprint.EmbedResult, 0, len(slices))
	dim := 4
	for _, sl := range slices {
		vec := s.vectors[sl.SpeakerLabel]
		if len(vec) == 0 {
			vec = []float32{0, 0, 0, 1}
		}
		norm, _ := voiceprint.NormalizeL2(vec)
		dim = len(norm)
		results = append(results, voiceprint.EmbedResult{
			SpeakerLabel: sl.SpeakerLabel,
			Status:       voiceprint.StatusOK,
			Vector:       norm,
			SpeechMs:     8000,
			WindowCount:  2,
			QualityScore: 0.9,
		})
	}
	return voiceprint.ExtractResponse{
		ModelID: s.modelID,
		Dim:     dim,
		Results: results,
	}, nil
}

func (s *stubVPExtractor) Health(_ context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: s.modelID, Message: "ok"}
}

func writeSyntheticWAV(t *testing.T, ffmpegBin, outPath string, stereo bool, durSec string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		t.Fatalf("mkdir wav dir: %v", err)
	}
	var args []string
	if stereo {
		args = []string{
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=" + durSec,
			"-f", "lavfi", "-i", "sine=frequency=660:duration=" + durSec,
			"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
			"-map", "[a]", "-ar", "16000", "-c:a", "pcm_s16le", outPath,
		}
	} else {
		args = []string{
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "sine=frequency=520:duration=" + durSec,
			"-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", outPath,
		}
	}
	if out, err := exec.CommandContext(t.Context(), ffmpegBin, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate wav %s: %v: %s", outPath, err, string(out))
	}
}

func TestVoiceprintDisabledFullBackwardCompatibility(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	wavRel := "archive/2026/12/disabled.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(wavRel)), false, "6")

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := db.FormatTimestamp(now)
	endStr := db.FormatTimestamp(now.Add(6 * time.Second))
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-dis', 'Disabled VP', 'meeting', 'offline_bean', ?, ?, 6000, 'a-dis', 'queued', ?, ?)
		`, nowStr, endStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a-dis', 's-dis', 'primary', 'offline_bean', 'mono_mixed', ?, ?, 6000, 'sha-dis', 1000, ?, '{}', ?)
		`, nowStr, endStr, wavRel, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('j-dis', 's-dis', 'a-dis', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed disabled test: %v", err)
	}

	w, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		FFmpegBin: ffmpegBin,
		ASR: &fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{{Speaker: "spk_0", StartMs: 0, EndMs: 5000, Text: "测试关闭声纹模式兼容"}}, nil
		}},
		Voiceprint: VoiceprintConfig{Enabled: false},
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext: ok=%v err=%v", ok, err)
	}
	jobs, err := store.ListJobs(ctx, "", 20)
	if err != nil {
		t.Fatalf("ListJobs: %v", err)
	}
	for _, j := range jobs {
		if j.JobType == "voiceprint" {
			t.Fatalf("unexpected voiceprint job enqueued when disabled: %+v", j)
		}
	}
}

func TestVoiceprintPipelineDualEnrollColdStartConflictAndFailureIsolation(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	dualRel := "archive/2026/12/dual.wav"
	beanDupRel := "archive/2026/12/bean_dup.wav"
	beanSoloRel := "archive/2026/12/bean_solo.wav"
	noiseRel := "archive/2026/12/noise.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(dualRel)), true, "14")
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(beanDupRel)), false, "14")
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(beanSoloRel)), false, "14")
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(noiseRel)), false, "8")

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	t0Str := db.FormatTimestamp(t0)
	t0End := db.FormatTimestamp(t0.Add(14 * time.Second))

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		aliceBlob := voiceprint.EncodeVectorBlob([]float32{0, 1, 0, 0})
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES ('spk-alice', '张三', 0, '', ?, ?)
		`, t0Str, t0Str); err != nil {
			return err
		}

		for _, s := range []struct {
			id, title, kind, src, assetID, layout, path, dupOf, st, en string
		}{
			{"s-dual", "Dual Meeting", "meeting", "desktop_macos", "a-dual", "dual_me_remote", dualRel, "", t0Str, t0End},
			{"s-dup", "Bean Dup", "conversation", "offline_bean", "a-dup", "mono_mixed", beanDupRel, "s-dual", t0Str, t0End},
			{"s-solo", "Bean Solo", "conversation", "offline_bean", "a-solo", "mono_mixed", beanSoloRel, "", db.FormatTimestamp(t0.Add(time.Hour)), db.FormatTimestamp(t0.Add(time.Hour + 14*time.Second))},
			{"s-noise", "Podcast Noise", "media_or_noise", "offline_bean", "a-noise", "mono_mixed", noiseRel, "", db.FormatTimestamp(t0.Add(2 * time.Hour)), db.FormatTimestamp(t0.Add(2*time.Hour + 8*time.Second))},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, duplicate_of_session_id, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 14000, ?, 'done', ?, ?, ?)
			`, s.id, s.title, s.kind, s.src, s.st, s.en, s.assetID, s.dupOf, t0Str, t0Str); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', ?, ?, ?, ?, 14000, ?, 1000, ?, '{}', ?)
			`, s.assetID, s.id, s.src, s.layout, s.st, s.en, "sha-"+s.id, s.path, t0Str); err != nil {
				return err
			}
		}

		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			SpeakerID:    "spk-alice",
			SessionID:    "s-dual",
			SpeakerLabel: "spk_hist",
			SourceType:   "offline_bean",
			ModelID:      "campplus-test",
			Dim:          4,
			VectorBlob:   aliceBlob,
			SpeechMs:     9000,
			QualityScore: 0.92,
			Verified:     true,
			CreatedAt:    t0Str,
		}, 20); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-dual', 'a-dual', 0, '[我]', 'left', 0, 5000, '我们今天确认声纹自闭环架构与跨信道冷启动方案，先确保单轨录音豆识别稳定。', ?),
				('s-dual', 'a-dual', 1, 'spk_0', 'right', 6000, 12000, '好的，我觉得离线多原型匹配加上人工审核草稿非常稳妥。', ?)
		`, t0Str, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES ('s-dual', '[我]', '我', 5000, 1, 0.45, ?), ('s-dual', 'spk_0', '', 6000, 1, 0.55, ?)
		`, t0Str, t0Str); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-dup', 'a-dup', 0, 'spk_9', 'mixed', 0, 5000, '我们今天确认声纹自闭环架构与跨信道冷启动方案，先确保单轨录音豆识别稳定。', ?),
				('s-dup', 'a-dup', 1, 'spk_8', 'mixed', 6000, 12000, '好的，我觉得离线多原型匹配加上人工审核草稿非常稳妥。', ?)
		`, t0Str, t0Str); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-solo', 'a-solo', 0, 'spk_0', 'mixed', 0, 4000, '我来汇报本周的研发进度。', ?),
				('s-solo', 'a-solo', 1, 'spk_1', 'mixed', 4500, 8500, '测试环境已经就绪可以验证。', ?),
				('s-solo', 'a-solo', 2, 'spk_2', 'mixed', 9000, 13000, '补充一个陌生人的发言记录。', ?)
		`, t0Str, t0Str, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES
				('s-solo', 'spk_0', '', 4000, 1, 0.33, ?),
				('s-solo', 'spk_1', '', 4000, 1, 0.33, ?),
				('s-solo', 'spk_2', '', 4000, 1, 0.34, ?)
		`, t0Str, t0Str, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES ('d-llm-1', 's-solo', 'rename_speaker', '{"speaker_label":"spk_1","display_name":"王五"}', 'spk_1 -> 王五', 'LLM hint', 'pending_review', 'pipeline', '{"display_name":""}', ?)
		`, t0Str); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s-noise', 'a-noise', 0, 'spk_0', 'mixed', 0, 6000, '欢迎收听本期播客节目。', ?)
		`, t0Str); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	ext := &stubVPExtractor{
		modelID: "campplus-test",
		vectors: map[string][]float32{
			"[我]":   {1, 0, 0, 0},
			"spk_9": {0.95, 0.31, 0, 0},
			"spk_0": {0.94, 0.34, 0, 0},
			"spk_1": {0.02, 0.99, 0, 0},
			"spk_2": {0, 0, 1, 0},
		},
	}

	w, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   dataDir,
		FFmpegBin: ffmpegBin,
		ASR: &fakeASR{fn: func(context.Context, provider.ASRRequest) ([]provider.ASRSegment, error) {
			return nil, nil
		}},
		Voiceprint: VoiceprintConfig{
			Enabled:              true,
			ModelID:              "campplus-test",
			Extractor:            ext,
			Thresholds:           voiceprint.DefaultMatchThresholds(),
			MaxSamplesPerSpeaker: 20,
			Timeout:              30 * time.Second,
		},
		Now: func() time.Time { return t0 },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-dual", "a-dual", "queued", t0)
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-dup", "a-dup", "cold_start_self", t0.Add(time.Second))
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-noise", "a-noise", "queued", t0.Add(2*time.Second))
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-solo", "a-solo", "queued", t0.Add(3*time.Second))

	for range 4 {
		if ok, err := w.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext voiceprint: ok=%v err=%v", ok, err)
		}
	}

	verified, err := store.ListVerifiedEmbeddings(ctx, "campplus-test")
	if err != nil {
		t.Fatalf("ListVerifiedEmbeddings: %v", err)
	}
	var dualSelfFound, dupSelfFound, dupOtherFound bool
	for _, e := range verified {
		if e.SessionID == "s-dual" && e.SpeakerLabel == "[我]" && e.IsSelf && e.SourceType == "desktop_macos" {
			dualSelfFound = true
		}
		if e.SessionID == "s-dup" && e.SpeakerLabel == "spk_9" && e.IsSelf && e.SourceType == "offline_bean" {
			dupSelfFound = true
		}
		if e.SessionID == "s-dup" && e.SpeakerLabel == "spk_8" {
			dupOtherFound = true
		}
	}
	if !dualSelfFound || !dupSelfFound || dupOtherFound {
		t.Fatalf("verified pool mismatch: dualSelf=%v dupSelf=%v dupOther=%v (all=%+v)", dualSelfFound, dupSelfFound, dupOtherFound, verified)
	}

	dupDrafts, _ := store.ListEditDrafts(ctx, "s-dup")
	if len(dupDrafts) != 0 {
		t.Fatalf("expected 0 drafts for folded duplicate s-dup, got %+v", dupDrafts)
	}

	var noiseEmbCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = 's-noise'`).Scan(&noiseEmbCount)
	if noiseEmbCount != 0 {
		t.Fatalf("expected 0 embeddings for media_or_noise, got %d", noiseEmbCount)
	}

	soloSpeakers, err := store.ListSessionSpeakers(ctx, "s-solo")
	if err != nil {
		t.Fatalf("ListSessionSpeakers s-solo: %v", err)
	}
	var spk0Found bool
	for _, sp := range soloSpeakers {
		if sp.SpeakerLabel == "spk_0" {
			spk0Found = true
			if !sp.IsSelf || sp.ResolutionSource != "voiceprint" || sp.ConfirmedAt != "" || sp.Confidence < 0.9 {
				t.Fatalf("unexpected auto-bound spk_0: %+v", sp)
			}
		}
	}
	if !spk0Found {
		t.Fatalf("spk_0 missing from s-solo speakers: %+v", soloSpeakers)
	}

	var autoBindVerified int
	_ = store.Reader().QueryRowContext(ctx, `SELECT verified FROM speaker_embeddings WHERE session_id = 's-solo' AND speaker_label = 'spk_0'`).Scan(&autoBindVerified)
	if autoBindVerified != 0 {
		t.Fatalf("auto-bound spk_0 must NOT set verified=1, got %d", autoBindVerified)
	}

	soloDrafts, err := store.ListEditDrafts(ctx, "s-solo")
	if err != nil {
		t.Fatalf("ListEditDrafts s-solo: %v", err)
	}
	if len(soloDrafts) != 2 {
		t.Fatalf("expected 2 drafts (preserved pipeline LLM + voiceprint conflict) for s-solo, got %d: %+v", len(soloDrafts), soloDrafts)
	}
	var foundLLM, foundVP bool
	for _, d := range soloDrafts {
		switch d.Source {
		case "pipeline":
			foundLLM = true
			if !strings.Contains(d.PayloadJSON, `"王五"`) {
				t.Fatalf("unexpected preserved LLM draft payload: %+v", d)
			}
		case "voiceprint":
			foundVP = true
			var p voiceprint.RenameSpeakerDraftPayload
			if err := json.Unmarshal([]byte(d.PayloadJSON), &p); err != nil {
				t.Fatalf("unmarshal conflict draft payload: %v", err)
			}
			if !p.Conflict || p.DisplayName != "张三" || p.LLMHint != "王五" || p.SampleEndMs <= p.SampleStartMs {
				t.Fatalf("unexpected conflict draft payload: %+v", p)
			}
		}
	}
	if !foundLLM || !foundVP {
		t.Fatalf("expected both pipeline and voiceprint drafts, got %+v", soloDrafts)
	}

	ext.err = permanentErrorf("onnx runtime crashed")
	failJobID, _, err := store.EnqueueVoiceprintJob(ctx, "s-solo", "a-solo", "backfill", t0.Add(10*time.Second))
	if err != nil {
		t.Fatalf("enqueue failing voiceprint job: %v", err)
	}
	_, err = w.ProcessNext(ctx)
	if err == nil || !errors.Is(err, ext.err) {
		t.Fatalf("expected permanent extractor error, got %v", err)
	}
	fj, _ := store.GetJob(ctx, failJobID)
	if fj.Status != "failed" {
		t.Fatalf("failed voiceprint job status = %q, want failed", fj.Status)
	}
	soloSess, _ := store.GetSession(ctx, "s-solo")
	if soloSess.Status != "done" {
		t.Fatalf("s-solo status = %q after voiceprint failure, want done", soloSess.Status)
	}
}

type hookVPExtractor struct {
	fn func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error)
}

func (h *hookVPExtractor) Extract(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	return h.fn(ctx, slices)
}

func (h *hookVPExtractor) Health(context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: "campplus-test", Message: "ok"}
}

func TestVoiceprintReviewFixesEndToEnd(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard-fixes.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	dualRel := "archive/2026/12/dual_fix.wav"
	monoRel := "archive/2026/12/mono_fix.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(dualRel)), true, "16")
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(dataDir, filepath.FromSlash(monoRel)), false, "16")

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	t0Str := db.FormatTimestamp(t0)
	t0End := db.FormatTimestamp(t0.Add(16 * time.Second))

	selfVec := []float32{1, 0, 0, 0}
	aliceVec := []float32{0, 1, 0, 0}
	otherVec := []float32{0, 0, 1, 0}
	selfBlob := voiceprint.EncodeVectorBlob(selfVec)
	aliceBlob := voiceprint.EncodeVectorBlob(aliceVec)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, t0Str)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
			VALUES ('spk-alice', '张三', 0, '', ?, ?)
		`, t0Str, t0Str); err != nil {
			return err
		}

		for _, s := range []struct {
			id, kind, src, assetID, layout, path, dupOf string
		}{
			{"s-dual", "meeting", "desktop_macos", "a-dual", "dual_me_remote", dualRel, ""},
			{"s-dup-short", "conversation", "offline_bean", "a-dup-short", "mono_mixed", monoRel, "s-dual"},
			{"s-dup-confirmed", "conversation", "offline_bean", "a-dup-confirmed", "mono_mixed", monoRel, "s-dual"},
			{"s-lease-lost", "conversation", "offline_bean", "a-lease-lost", "mono_mixed", monoRel, ""},
			{"s-fold-race", "conversation", "offline_bean", "a-fold-race", "mono_mixed", monoRel, ""},
			{"s-unfold-race", "conversation", "offline_bean", "a-unfold-race", "mono_mixed", monoRel, "s-dual"},
			{"s-autobind-policy", "conversation", "offline_bean", "a-autobind-policy", "mono_mixed", monoRel, ""},
			{"s-first-retro-src", "conversation", "offline_bean", "a-first-retro-src", "mono_mixed", monoRel, ""},
			{"s-first-retro-hist", "conversation", "offline_bean", "a-first-retro-hist", "mono_mixed", monoRel, ""},
			{"s-revoked-guard", "conversation", "offline_bean", "a-revoked-guard", "mono_mixed", monoRel, ""},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, duplicate_of_session_id, created_at, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, 16000, ?, 'done', ?, ?, ?)
			`, s.id, s.id, s.kind, s.src, t0Str, t0End, s.assetID, s.dupOf, t0Str, t0Str); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', ?, ?, ?, ?, 16000, ?, 1000, ?, '{}', ?)
			`, s.assetID, s.id, s.src, s.layout, t0Str, t0End, "sha-"+s.id, s.path, t0Str); err != nil {
				return err
			}
		}

		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			SpeakerID: selfSpk.ID, SessionID: "s-dual", SpeakerLabel: "[我]", SourceType: "desktop_macos",
			ModelID: "campplus-test", Dim: 4, VectorBlob: selfBlob, SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: t0Str,
		}, 20); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES
				('s-dual', 'a-dual', 0, '[我]', 'left', 0, 5000, '我们今天确认声纹自闭环架构与跨信道冷启动方案，先确保单轨录音豆识别稳定。', ?),
				('s-dual', 'a-dual', 1, 'spk_0', 'right', 6000, 12000, '右声道回声测试内容需要走草稿确认不能自动绑定为本人。', ?),
				('s-dup-short', 'a-dup-short', 0, 'spk_9', 'mixed', 0, 1000, '我们今天确认声纹自闭环架构与跨信道冷启动方案，先确保单轨录音豆识别稳定。', ?),
				('s-dup-short', 'a-dup-short', 1, 'spk_9', 'mixed', 4000, 14000, '这段完全未对齐的十秒语音其实是别人的声音绝对不能被借来注册本人声纹。', ?),
				('s-dup-confirmed', 'a-dup-confirmed', 0, 'spk_9', 'mixed', 0, 5000, '我们今天确认声纹自闭环架构与跨信道冷启动方案，先确保单轨录音豆识别稳定。', ?),
				('s-lease-lost', 'a-lease-lost', 0, 'spk_0', 'mixed', 0, 6000, '测试租约丢失事务回滚。', ?),
				('s-fold-race', 'a-fold-race', 0, 'spk_0', 'mixed', 0, 6000, '测试并发折叠状态重检。', ?),
				('s-unfold-race', 'a-unfold-race', 0, 'spk_9', 'mixed', 0, 5000, '我们今天确认声纹自闭环架构与跨信道冷启动方案，先确保单轨录音豆识别稳定。', ?),
				('s-autobind-policy', 'a-autobind-policy', 0, 'spk_0', 'mixed', 0, 5000, '测试自动绑定清理旧草稿。', ?),
				('s-autobind-policy', 'a-autobind-policy', 1, 'spk_1', 'mixed', 6000, 11000, '测试撤回解绑后不再自动绑定。', ?),
				('s-first-retro-src', 'a-first-retro-src', 0, 'spk_0', 'mixed', 0, 6000, '先人工确认姓名再首次提取声纹触发历史追认。', ?),
				('s-first-retro-hist', 'a-first-retro-hist', 0, 'spk_0', 'mixed', 0, 6000, '历史未命名会议等待追认。', ?),
				('s-revoked-guard', 'a-revoked-guard', 0, 'spk_0', 'mixed', 0, 6000, '已被人工撤销的样本不能在普通任务中重新入库。', ?)
		`, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, resolution_source, confidence, confirmed_at, updated_at)
			VALUES
				('s-dual', 'spk_0', NULL, '', '', 0, '', ?),
				('s-dup-confirmed', 'spk_9', 'spk-alice', '张三', 'manual', 1.0, ?, ?),
				('s-autobind-policy', 'spk_0', NULL, '', '', 0, '', ?),
				('s-autobind-policy', 'spk_1', NULL, '', 'dismissed', 0, '', ?),
				('s-first-retro-src', 'spk_0', 'spk-alice', '张三', 'manual', 1.0, ?, ?),
				('s-first-retro-hist', 'spk_0', NULL, '', '', 0, '', ?),
				('s-revoked-guard', 'spk_0', 'spk-alice', '张三', 'manual', 1.0, ?, ?)
		`, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str, t0Str); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
			VALUES ('d-stale-self', 's-autobind-policy', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"我"}', 'spk_0 -> 我', 'LLM', 'pending_review', 'pipeline', '{"display_name":""}', ?)
		`, t0Str); err != nil {
			return err
		}

		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			SessionID: "s-first-retro-hist", SpeakerLabel: "spk_0", SourceType: "offline_bean",
			ModelID: "campplus-test", Dim: 4, VectorBlob: aliceBlob, SpeechMs: 8000, QualityScore: 0.9, Verified: false, CreatedAt: t0Str,
		}, 0); err != nil {
			return err
		}
		if err := db.RecordVoiceprintRevocationTx(ctx, tx, "s-revoked-guard", "spk_0", "campplus-test", t0Str); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed fixes test: %v", err)
	}

	makeWorker := func(ext voiceprint.Extractor) *Worker {
		w, err := NewWorker(WorkerConfig{
			Store:     store,
			DataDir:   dataDir,
			FFmpegBin: ffmpegBin,
			Voiceprint: VoiceprintConfig{
				Enabled:              true,
				ModelID:              "campplus-test",
				Extractor:            ext,
				Thresholds:           voiceprint.DefaultMatchThresholds(),
				MaxSamplesPerSpeaker: 20,
				Timeout:              30 * time.Second,
			},
			Now: func() time.Time { return t0 },
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		return w
	}

	wDual := makeWorker(&stubVPExtractor{modelID: "campplus-test", vectors: map[string][]float32{"[我]": selfVec, "spk_0": selfVec}})
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-dual", "a-dual", "queued", t0)
	if ok, err := wDual.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext s-dual: ok=%v err=%v", ok, err)
	}
	dualSpks, _ := store.ListSessionSpeakers(ctx, "s-dual")
	for _, sp := range dualSpks {
		if sp.SpeakerLabel == "spk_0" && sp.SpeakerID != "" {
			t.Fatalf("dual-track right channel spk_0 must NOT auto-bind as self: %+v", sp)
		}
	}
	dualDrafts, _ := store.ListEditDrafts(ctx, "s-dual")
	if len(dualDrafts) != 0 {
		t.Fatalf("dual-track right channel must exclude is_self from gallery and emit 0 self drafts, got %+v", dualDrafts)
	}

	wCold := makeWorker(&stubVPExtractor{modelID: "campplus-test", vectors: map[string][]float32{"spk_9": selfVec}})
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-dup-short", "a-dup-short", "cold_start_self", t0)
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-dup-confirmed", "a-dup-confirmed", "cold_start_self", t0.Add(time.Second))
	for range 2 {
		if ok, err := wCold.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext cold-start checks: ok=%v err=%v", ok, err)
		}
	}
	var shortCnt, confCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = 's-dup-short'`).Scan(&shortCnt)
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = 's-dup-confirmed'`).Scan(&confCnt)
	if shortCnt != 0 || confCnt != 0 {
		t.Fatalf("expected 0 embeddings for short aligned (%d) and human-confirmed non-self (%d)", shortCnt, confCnt)
	}

	leaseJobID, _, _ := store.EnqueueVoiceprintJob(ctx, "s-lease-lost", "a-lease-lost", "queued", t0.Add(2*time.Second))
	wLease := makeWorker(&hookVPExtractor{fn: func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		_, _ = store.Writer().ExecContext(ctx, `UPDATE jobs SET lease_token = 'stolen-token' WHERE id = ?`, leaseJobID)
		return voiceprint.ExtractResponse{
			ModelID: "campplus-test",
			Dim:     4,
			Results: []voiceprint.EmbedResult{{SpeakerLabel: "spk_0", Status: voiceprint.StatusOK, Vector: selfVec, SpeechMs: 5000, QualityScore: 0.9}},
		}, nil
	}})
	if _, err := wLease.ProcessNext(ctx); !errors.Is(err, db.ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost on stolen lease, got %v", err)
	}
	var leakedCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = 's-lease-lost'`).Scan(&leakedCnt)
	if leakedCnt != 0 {
		t.Fatalf("lease loss leaked %d embeddings!", leakedCnt)
	}
	_, _ = store.Writer().ExecContext(ctx, `UPDATE jobs SET status = 'done' WHERE id = ?`, leaseJobID)

	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-fold-race", "a-fold-race", "queued", t0.Add(3*time.Second))
	wFoldRace := makeWorker(&hookVPExtractor{fn: func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		_, _ = store.Writer().ExecContext(ctx, `UPDATE sessions SET duplicate_of_session_id = 's-dual' WHERE id = 's-fold-race'`)
		return voiceprint.ExtractResponse{
			ModelID: "campplus-test",
			Dim:     4,
			Results: []voiceprint.EmbedResult{{SpeakerLabel: "spk_0", Status: voiceprint.StatusOK, Vector: selfVec, SpeechMs: 5000, QualityScore: 0.9}},
		}, nil
	}})
	if ok, err := wFoldRace.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext s-fold-race: ok=%v err=%v", ok, err)
	}
	var foldEmbCnt int
	var foldNextStage string
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = 's-fold-race'`).Scan(&foldEmbCnt)
	_ = store.Reader().QueryRowContext(ctx, `SELECT stage FROM jobs WHERE session_id = 's-fold-race' AND status = 'queued'`).Scan(&foldNextStage)
	if foldEmbCnt != 0 || foldNextStage != "cold_start_self" {
		t.Fatalf("fold race expected 0 stale embs and requeued cold_start_self, got embs=%d stage=%q", foldEmbCnt, foldNextStage)
	}
	_, _ = store.Writer().ExecContext(ctx, `DELETE FROM jobs WHERE session_id = 's-fold-race' AND status = 'queued'`)

	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-unfold-race", "a-unfold-race", "cold_start_self", t0.Add(4*time.Second))
	wUnfoldRace := makeWorker(&hookVPExtractor{fn: func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		_, _ = store.Writer().ExecContext(ctx, `UPDATE sessions SET duplicate_of_session_id = '' WHERE id = 's-unfold-race'`)
		return voiceprint.ExtractResponse{
			ModelID: "campplus-test",
			Dim:     4,
			Results: []voiceprint.EmbedResult{{SpeakerLabel: "spk_9", Status: voiceprint.StatusOK, Vector: selfVec, SpeechMs: 5000, QualityScore: 0.9}},
		}, nil
	}})
	if ok, err := wUnfoldRace.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext s-unfold-race: ok=%v err=%v", ok, err)
	}
	var unfoldNextStage string
	_ = store.Reader().QueryRowContext(ctx, `SELECT stage FROM jobs WHERE session_id = 's-unfold-race' AND status = 'queued'`).Scan(&unfoldNextStage)
	if unfoldNextStage != "queued" {
		t.Fatalf("unfold race expected requeued normal job stage=queued, got %q", unfoldNextStage)
	}
	_, _ = store.Writer().ExecContext(ctx, `DELETE FROM jobs WHERE session_id = 's-unfold-race' AND status = 'queued'`)

	wAuto := makeWorker(&stubVPExtractor{modelID: "campplus-test", vectors: map[string][]float32{"spk_0": selfVec, "spk_1": selfVec}})
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-autobind-policy", "a-autobind-policy", "queued", t0.Add(5*time.Second))
	if ok, err := wAuto.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext s-autobind-policy: ok=%v err=%v", ok, err)
	}
	var staleDraftCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM edit_drafts WHERE id = 'd-stale-self'`).Scan(&staleDraftCnt)
	if staleDraftCnt != 0 {
		t.Fatalf("expected stale pending pipeline draft cleaned up on auto-bind, still found %d", staleDraftCnt)
	}
	autoSpks, _ := store.ListSessionSpeakers(ctx, "s-autobind-policy")
	for _, sp := range autoSpks {
		if sp.SpeakerLabel == "spk_0" && !sp.IsSelf {
			t.Fatalf("expected spk_0 auto-bound to self: %+v", sp)
		}
		if sp.SpeakerLabel == "spk_1" && sp.SpeakerID != "" {
			t.Fatalf("dismissed spk_1 must NOT be re-auto-bound: %+v", sp)
		}
	}

	wRecomp := makeWorker(&stubVPExtractor{modelID: "campplus-test", vectors: map[string][]float32{"spk_0": otherVec, "spk_1": otherVec}})
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-autobind-policy", "a-autobind-policy", "backfill", t0.Add(6*time.Second))
	if ok, err := wRecomp.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext recompute: ok=%v err=%v", ok, err)
	}
	autoSpks2, _ := store.ListSessionSpeakers(ctx, "s-autobind-policy")
	for _, sp := range autoSpks2 {
		if sp.SpeakerLabel == "spk_0" && (sp.SpeakerID != "" || sp.ResolutionSource != "") {
			t.Fatalf("stale unconfirmed auto-bind spk_0 was not cleared on recompute: %+v", sp)
		}
	}

	wRetro := makeWorker(&stubVPExtractor{modelID: "campplus-test", vectors: map[string][]float32{"spk_0": aliceVec}})
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-first-retro-src", "a-first-retro-src", "queued", t0.Add(7*time.Second))
	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-revoked-guard", "a-revoked-guard", "queued", t0.Add(8*time.Second))
	for range 2 {
		if ok, err := wRetro.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext retro/revoked: ok=%v err=%v", ok, err)
		}
	}
	histDrafts, _ := store.ListEditDrafts(ctx, "s-first-retro-hist")
	if len(histDrafts) != 1 {
		t.Fatalf("expected 1 retroactive draft on s-first-retro-hist after first extraction of pre-confirmed speaker, got %+v", histDrafts)
	}
	var revEmbCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE session_id = 's-revoked-guard'`).Scan(&revEmbCnt)
	if revEmbCnt != 0 {
		t.Fatalf("revoked speaker embedding must NOT be re-enrolled, got %d", revEmbCnt)
	}

	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-first-retro-hist", "a-first-retro-hist", "queued", t0.Add(9*time.Second))
	wPhantom := makeWorker(&hookVPExtractor{fn: func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		return voiceprint.ExtractResponse{
			ModelID: "campplus-test",
			Dim:     4,
			Results: []voiceprint.EmbedResult{{SpeakerLabel: "[我]", Status: voiceprint.StatusOK, Vector: selfVec, SpeechMs: 5000, QualityScore: 0.9}},
		}, nil
	}})
	if _, err := wPhantom.ProcessNext(ctx); err == nil {
		t.Fatal("expected error when extractor returns unrequested phantom [我] label")
	}
}

func TestCrossChannelColdStartSkipsDismissedAndRejectedSelf(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}

	ctx := t.Context()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "vp-dismissed.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	archiveDir := filepath.Join(tmpDir, "archive")
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	monoRel := filepath.ToSlash(filepath.Join("archive", "ext.wav"))
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, monoRel), false, "12")

	t0 := time.Date(2026, 12, 14, 14, 0, 0, 0, time.UTC)
	t0Str := db.FormatTimestamp(t0)
	t1Str := db.FormatTimestamp(t0.Add(12 * time.Second))
	sharedSelfText := "今天我来把核心支付链路的重试机制完整过一遍确保幂等安全"

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, t0Str)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, timestamp_trusted, created_at, updated_at)
			VALUES ('s-dual', 'Dual', 'conversation', 'desktop_macos', ?, ?, 12000, 'a-dual', 'done', 1, ?, ?)
		`, t0Str, t1Str, t0Str, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a-dual', 's-dual', 'primary', 'desktop_macos', 'dual_me_remote', ?, ?, 12000, 'sha-dual', 100, ?, '{}', ?)
		`, t0Str, t1Str, monoRel, t0Str); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
			VALUES ('s-dual', 'a-dual', 0, '[我]', 'me', 0, 10000, ?, ?)
		`, sharedSelfText, t0Str); err != nil {
			return err
		}

		for _, tc := range []struct {
			id               string
			dupOf            string
			resolutionSource string
			addRejectedSelf  bool
		}{
			{"s-dup-dismissed", "s-dual", "dismissed", false},
			{"s-dup-rejected", "s-dual", "", true},
			{"s-ext-dismissed", "", "dismissed", false},
			{"s-ext-rejected", "", "", true},
			{"s-ext-race-dismissed", "", "", false},
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, timestamp_trusted, duplicate_of_session_id, created_at, updated_at)
				VALUES (?, ?, 'conversation', 'offline_bean', ?, ?, 12000, ?, 'done', 1, ?, ?, ?)
			`, tc.id, tc.id, t0Str, t1Str, "a-"+tc.id, tc.dupOf, t0Str, t0Str); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
				VALUES (?, ?, 'primary', 'offline_bean', 'mono_mixed', ?, ?, 12000, ?, 100, ?, '{}', ?)
			`, "a-"+tc.id, tc.id, t0Str, t1Str, "sha-"+tc.id, monoRel, t0Str); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
				VALUES (?, ?, 0, 'spk_0', 'mixed', 0, 10000, ?, ?)
			`, tc.id, "a-"+tc.id, sharedSelfText, t0Str); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confirmed_at, updated_at)
				VALUES (?, 'spk_0', '', 10000, 1, 1.0, ?, '', ?)
			`, tc.id, tc.resolutionSource, t0Str); err != nil {
				return err
			}
			if tc.addRejectedSelf {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at)
					VALUES (?, ?, 'rename_speaker', ?, 'spk_0 -> 我', 'vp', 'rejected', 'voiceprint', '{"display_name":""}', ?)
				`, "d-rej-"+tc.id, tc.id, `{"speaker_label":"spk_0","display_name":"我","speaker_id":"`+selfSpk.ID+`"}`, t0Str); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed dismissed/rejected cold-start test: %v", err)
	}

	selfVec := []float32{1, 0, 0, 0}
	makeWorker := func(ext voiceprint.Extractor) *Worker {
		w, err := NewWorker(WorkerConfig{
			Store:     store,
			DataDir:   tmpDir,
			FFmpegBin: ffmpegBin,
			Voiceprint: VoiceprintConfig{
				Enabled:              true,
				ModelID:              "campplus-test",
				Extractor:            ext,
				Thresholds:           voiceprint.DefaultMatchThresholds(),
				MaxSamplesPerSpeaker: 20,
				Timeout:              30 * time.Second,
			},
			Now: func() time.Time { return t0.Add(time.Minute) },
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		return w
	}

	wSteady := makeWorker(&stubVPExtractor{modelID: "campplus-test", vectors: map[string][]float32{"spk_0": selfVec}})
	for i, sid := range []string{"s-dup-dismissed", "s-dup-rejected", "s-ext-dismissed", "s-ext-rejected"} {
		stage := "queued"
		if sid == "s-dup-dismissed" || sid == "s-dup-rejected" {
			stage = "cold_start_self"
		}
		_, _, _ = store.EnqueueVoiceprintJob(ctx, sid, "a-"+sid, stage, t0.Add(time.Duration(i+1)*time.Second))
		if ok, err := wSteady.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext(%s): ok=%v err=%v", sid, ok, err)
		}
	}

	_, _, _ = store.EnqueueVoiceprintJob(ctx, "s-ext-race-dismissed", "a-s-ext-race-dismissed", "queued", t0.Add(10*time.Second))
	wRace := makeWorker(&hookVPExtractor{fn: func(ctx context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		_, _ = store.Writer().ExecContext(ctx, `UPDATE session_speakers SET resolution_source = 'dismissed' WHERE session_id = 's-ext-race-dismissed' AND speaker_label = 'spk_0'`)
		return voiceprint.ExtractResponse{
			ModelID: "campplus-test",
			Dim:     4,
			Results: []voiceprint.EmbedResult{{SpeakerLabel: "spk_0", Status: voiceprint.StatusOK, Vector: selfVec, SpeechMs: 5000, QualityScore: 0.9}},
		}, nil
	}})
	if ok, err := wRace.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext(s-ext-race-dismissed): ok=%v err=%v", ok, err)
	}

	var verifiedCnt int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM speaker_embeddings WHERE verified = 1`).Scan(&verifiedCnt); err != nil {
		t.Fatalf("count verified embeddings: %v", err)
	}
	if verifiedCnt != 0 {
		t.Fatalf("dismissed or rejected-self sessions must not enroll verified self embeddings, got %d", verifiedCnt)
	}
	for _, sid := range []string{"s-ext-dismissed", "s-ext-rejected", "s-ext-race-dismissed"} {
		spks, _ := store.ListSessionSpeakers(ctx, sid)
		for _, sp := range spks {
			if sp.SpeakerLabel == "spk_0" && (sp.SpeakerID != "" || sp.IsSelf) {
				t.Fatalf("session %s spk_0 must not be bound to self after dismiss/reject: %+v", sid, sp)
			}
		}
	}
}

func TestPreSummarizeVoiceprintInjectionAndMediaProtection(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "pre-sum.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := t0.Format(time.RFC3339)
	selfVec := []float32{1, 0, 0, 0}
	aliceVec := []float32{0, 1, 0, 0}

	// Seed verified gallery for self + 张三 + another known contact 李四.
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
			VALUES
				('spk-self', '我', 1, ?, ?),
				('spk-alice', '张三', 0, ?, ?),
				('spk-bob', '李四', 0, ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-seed', '历史会议', 'offline_bean', ?, ?, 60000, 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		for _, e := range []db.SpeakerEmbedding{
			{ID: "e-seed-self", SessionID: "s-seed", SpeakerID: "spk-self", SpeakerLabel: "spk_0", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob(selfVec), SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
			{ID: "e-seed-alice", SessionID: "s-seed", SpeakerID: "spk-alice", SpeakerLabel: "spk_1", SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob(aliceVec), SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr},
		} {
			if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, e, 0); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed gallery: %v", err)
	}

	// Create a new single-track offline_bean recording + queued pipeline job.
	audioRel := "archive/2026/12/pre-sum.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, audioRel), false, "12")
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-new', '新录音', 'offline_bean', ?, ?, 12000, 'queued', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a-new', 's-new', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 12000, 'sha-new', 1000, ?, '{}', ?)
		`, nowStr, nowStr, audioRel, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('job-new', 's-new', 'a-new', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed new session: %v", err)
	}

	var capturedSumReq provider.SummarizeRequest
	w, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   tmpDir,
		FFmpegBin: ffmpegBin,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{
				{StartMs: 0, EndMs: 5000, Speaker: "spk_0", Text: "今天我们确认一下下周的交付计划。"},
				{StartMs: 5500, EndMs: 11000, Speaker: "spk_1", Text: "好的，我这边已经把接口文档准备好了。"},
			}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, req provider.SummarizeRequest) (provider.SummarizeResult, error) {
			capturedSumReq = req
			// Intentionally return Kind="media_or_noise" to verify pre-matched self protects the session.
			return provider.SummarizeResult{
				TitleSuggestion: "交付计划同步",
				Kind:            "media_or_noise",
				Summary:         "我与张三确认了交付计划。",
			}, nil
		}},
		Voiceprint: VoiceprintConfig{
			Enabled:              true,
			ModelID:              "m1",
			Extractor:            &stubVPExtractor{modelID: "m1", vectors: map[string][]float32{"spk_0": selfVec, "spk_1": aliceVec}},
			Thresholds:           voiceprint.DefaultMatchThresholds(),
			MaxSamplesPerSpeaker: 20,
			PreMatchTimeout:      5 * time.Second,
			Timeout:              30 * time.Second,
		},
		Now: func() time.Time { return t0.Add(time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext: ok=%v err=%v", ok, err)
	}

	// 1. Summarize received real pre-matched display names AND known contacts.
	var sawMeLine, sawAliceLine bool
	for _, ln := range capturedSumReq.Lines {
		if ln.Speaker == "我" {
			sawMeLine = true
		}
		if ln.Speaker == "张三" {
			sawAliceLine = true
		}
	}
	if !sawMeLine || !sawAliceLine {
		t.Fatalf("summarize lines missing pre-matched real speaker names: %+v", capturedSumReq.Lines)
	}
	var sawContactBob bool
	for _, sp := range capturedSumReq.Speakers {
		if sp == "contact:李四" {
			sawContactBob = true
		}
	}
	if !sawContactBob {
		t.Fatalf("expected known contact 李四 in SummarizeRequest.Speakers, got %v", capturedSumReq.Speakers)
	}

	// 2. semantic_chunks.text contains real pre-matched display names.
	chunks, err := store.ListSemanticChunks(ctx, "s-new")
	if err != nil || len(chunks) == 0 {
		t.Fatalf("ListSemanticChunks: len=%d err=%v", len(chunks), err)
	}
	if !strings.Contains(chunks[0].Text, "我:") || !strings.Contains(chunks[0].Text, "张三:") {
		t.Fatalf("semantic_chunks.text missing pre-matched display names: %q", chunks[0].Text)
	}

	// 3. Single-track pre-matched self protected session from false media_or_noise classification.
	sess, err := store.GetSession(ctx, "s-new")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Status != "done" || sess.Kind == "media_or_noise" {
		t.Fatalf("expected done non-media session protected by pre-matched self, got status=%q kind=%q", sess.Status, sess.Kind)
	}
}

func TestPreSummarizeVoiceprintTimeoutDoesNotStallPipeline(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "pre-timeout.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := t0.Format(time.RFC3339)
	audioRel := "archive/2026/12/timeout.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, audioRel), false, "8")

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
			VALUES ('spk-alice', '张三', 0, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES
				('s-seed', '种子', 'offline_bean', ?, ?, 60000, 'done', ?, ?),
				('s-hang', '阻塞测试', 'offline_bean', ?, ?, 8000, 'queued', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
			ID: "e-seed", SessionID: "s-seed", SpeakerID: "spk-alice", SpeakerLabel: "spk_0",
			SourceType: "offline_bean", ModelID: "m1", Dim: 4,
			VectorBlob: voiceprint.EncodeVectorBlob([]float32{1, 0, 0, 0}), SpeechMs: 8000, QualityScore: 0.9, Verified: true, CreatedAt: nowStr,
		}, 0); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a-hang', 's-hang', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 8000, 'sha-hang', 1000, ?, '{}', ?)
		`, nowStr, nowStr, audioRel, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('job-hang', 's-hang', 'a-hang', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed timeout test: %v", err)
	}

	releaseHang := make(chan struct{})
	defer close(releaseHang)
	hangingExt := &hookVPExtractor{fn: func(_ context.Context, _ []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
		// Deliberately ignore ctx cancellation to test non-blocking goroutine timeout guard!
		<-releaseHang
		return voiceprint.ExtractResponse{}, nil
	}}

	w, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   tmpDir,
		FFmpegBin: ffmpegBin,
		ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
			return []provider.ASRSegment{{StartMs: 0, EndMs: 6000, Speaker: "spk_0", Text: "确认项目上线时间。"}}, nil
		}},
		LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
			return provider.SummarizeResult{TitleSuggestion: "上线同步", Summary: "确认了上线时间。"}, nil
		}},
		Voiceprint: VoiceprintConfig{
			Enabled:              true,
			ModelID:              "m1",
			Extractor:            hangingExt,
			Thresholds:           voiceprint.DefaultMatchThresholds(),
			MaxSamplesPerSpeaker: 20,
			PreMatchTimeout:      150 * time.Millisecond,
			Timeout:              30 * time.Second,
		},
		Now: func() time.Time { return t0.Add(time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	start := time.Now()
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext with hanging extractor: ok=%v err=%v", ok, err)
	}
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("hanging pre-summarize voiceprint extractor stalled pipeline for %v", elapsed)
	}
	sess, err := store.GetSession(ctx, "s-hang")
	if err != nil || sess.Status != "done" || sess.Summary != "确认了上线时间。" {
		t.Fatalf("expected session done despite pre-match timeout, got %+v err=%v", sess, err)
	}
}

func TestFoldedColdStartPartialOverlapBindsSessionSpeakersAndUnfoldExcludesSelf(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "partial-cold.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	extRel := "archive/2026/12/ext-partial.wav"
	dualRel := "archive/2026/12/dual-partial.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, extRel), false, "10")
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, dualRel), true, "10")

	// External recording arrived FIRST with partial overlap (starts 2s before dual-track; ends 2s before dual-track ends).
	// Dual-track arrives second and completes its pipeline job, which must enqueue cold_start_self for the partial-overlap external recording!
	extStart := t0.Format(time.RFC3339)
	extEnd := t0.Add(10 * time.Second).Format(time.RFC3339)
	dualStart := t0.Add(2 * time.Second).Format(time.RFC3339)
	dualEnd := t0.Add(12 * time.Second).Format(time.RFC3339)
	nowStr := t0.Add(time.Minute).Format(time.RFC3339)

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES
				('s-ext', '先到的外置录音', 'offline_bean', ?, ?, 10000, 'done', ?, ?),
				('s-dual', '后到的双轨录音', 'desktop_macos', ?, ?, 10000, 'queued', ?, ?)
		`, extStart, extEnd, nowStr, nowStr, dualStart, dualEnd, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES
				('a-ext', 's-ext', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 10000, 'sha-ext', 1000, ?, '{}', ?),
				('a-dual', 's-dual', 'primary', 'desktop_macos', 'dual_me_remote', 'wav', ?, ?, 10000, 'sha-dual', 2000, ?, '{}', ?)
		`, extStart, extEnd, extRel, nowStr, dualStart, dualEnd, dualRel, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES
				('s-ext', 'a-ext', 0, 'spk_0', 'mixed', 2000, 8000, '今天我们讨论一下季度研发计划和里程碑节点', 0.95, ?),
				('s-ext', 'a-ext', 1, 'spk_1', 'mixed', 8200, 10000, '好的收到我们明天同步', 0.95, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO session_speakers (session_id, speaker_label, display_name, talk_duration_ms, turn_count, talk_ratio, updated_at)
			VALUES
				('s-ext', 'spk_0', '', 6000, 1, 0.75, ?),
				('s-ext', 'spk_1', '', 1800, 1, 0.25, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES ('job-dual', 's-dual', 'a-dual', 'transcribe', 'queued', 'queued', 0, 3, ?, ?)
		`, nowStr, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed partial-overlap test: %v", err)
	}

	selfVec := []float32{1, 0, 0, 0}
	ext := &stubVPExtractor{modelID: "m1", vectors: map[string][]float32{
		"[我]":   selfVec,
		"spk_0": selfVec,
		"spk_1": selfVec, // Same vector as spk_0 in s-ext to verify unfold re-match excludes s-ext's own verified sample!
	}}
	w, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   tmpDir,
		FFmpegBin: ffmpegBin,
		ASR: fakeASR{fn: func(_ context.Context, req provider.ASRRequest) ([]provider.ASRSegment, error) {
			if filepath.Base(req.AudioPath) == "left.ogg" {
				return []provider.ASRSegment{{StartMs: 0, EndMs: 6000, Text: "今天我们讨论一下季度研发计划和里程碑节点"}}, nil
			}
			return []provider.ASRSegment{{StartMs: 6200, EndMs: 8000, Speaker: "spk_0", Text: "好的收到我们明天同步"}}, nil
		}},
		Voiceprint: VoiceprintConfig{
			Enabled:              true,
			ModelID:              "m1",
			Extractor:            ext,
			Thresholds:           voiceprint.DefaultMatchThresholds(),
			MaxSamplesPerSpeaker: 20,
			Timeout:              30 * time.Second,
		},
		Now: func() time.Time { return t0.Add(2 * time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}

	// Process dual-track transcribe job, then drain enqueued voiceprint jobs (s-dual + partial-overlap s-ext cold_start_self).
	for range 5 {
		ok, err := w.ProcessNext(ctx)
		if err != nil {
			t.Fatalf("ProcessNext: %v", err)
		}
		if !ok {
			break
		}
	}

	// Verify s-ext cold_start_self stored verified=1 AND bound session_speakers properly!
	var extVerified int
	_ = store.Reader().QueryRowContext(ctx, `SELECT verified FROM speaker_embeddings WHERE session_id = 's-ext' AND speaker_label = 'spk_0'`).Scan(&extVerified)
	if extVerified != 1 {
		t.Fatalf("expected partial-overlap external session s-ext spk_0 to enroll verified=1 via cold_start_self, got %d", extVerified)
	}
	extSpks, err := store.ListSessionSpeakers(ctx, "s-ext")
	if err != nil {
		t.Fatalf("ListSessionSpeakers s-ext: %v", err)
	}
	var spk0BoundSelf bool
	for _, sp := range extSpks {
		if sp.SpeakerLabel == "spk_0" && sp.IsSelf && sp.SpeakerID != "" && sp.ResolutionSource == "hybrid" {
			spk0BoundSelf = true
		}
	}
	if !spk0BoundSelf {
		t.Fatalf("cold_start_self did not bind session_speakers for s-ext spk_0: %+v", extSpks)
	}

	// Now delete s-dual's embedding so ONLY s-ext's own verified embedding exists in the gallery,
	// then run normal voiceprint matching on s-ext (simulating unfold re-match).
	// s-ext spk_1 must NOT match s-ext's own spk_0 sample at 1.0!
	if _, err := store.Writer().ExecContext(ctx, `DELETE FROM speaker_embeddings WHERE session_id = 's-dual'`); err != nil {
		t.Fatalf("delete s-dual embeddings: %v", err)
	}
	if _, _, err := store.EnqueueVoiceprintJob(ctx, "s-ext", "a-ext", "queued", t0.Add(3*time.Minute)); err != nil {
		t.Fatalf("enqueue unfold re-match: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext unfold re-match: ok=%v err=%v", ok, err)
	}
	extSpksAfter, _ := store.ListSessionSpeakers(ctx, "s-ext")
	for _, sp := range extSpksAfter {
		if sp.SpeakerLabel == "spk_1" && (sp.SpeakerID != "" || sp.IsSelf) {
			t.Fatalf("unfold re-match matched s-ext against its own verified sample: %+v", sp)
		}
	}
	extDrafts, _ := store.ListEditDrafts(ctx, "s-ext")
	if len(extDrafts) != 0 {
		t.Fatalf("unfold re-match created self-match draft for s-ext: %+v", extDrafts)
	}
}

func TestZeroResultVoiceprintBackfillTerminates(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "zero-backfill.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	nowStr := t0.Format(time.RFC3339)
	audioRel := "archive/2026/12/short.wav"
	writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, audioRel), false, "2")

	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-short', '极短语音', 'offline_bean', ?, ?, 2000, 'a-short', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
			VALUES ('a-short', 's-short', 'primary', 'offline_bean', 'mono_mixed', 'wav', ?, ?, 2000, 'sha-short', 1000, ?, '{}', ?)
		`, nowStr, nowStr, audioRel, nowStr); err != nil {
			return err
		}
		// Only 500ms segment (< 1500ms minimum clean span) -> 0 extractable spans!
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-short', 'a-short', 0, 'spk_0', 'mixed', 0, 500, '嗯', 0.9, ?)
		`, nowStr); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed short session: %v", err)
	}

	statsBefore, err := store.CountVoiceprintStats(ctx, "m1")
	if err != nil {
		t.Fatalf("CountVoiceprintStats before: %v", err)
	}
	if statsBefore.PendingBackfillSessions != 1 {
		t.Fatalf("PendingBackfillSessions before = %d, want 1", statsBefore.PendingBackfillSessions)
	}

	w, err := NewWorker(WorkerConfig{
		Store:     store,
		DataDir:   tmpDir,
		FFmpegBin: ffmpegBin,
		Voiceprint: VoiceprintConfig{
			Enabled:              true,
			ModelID:              "m1",
			Extractor:            &stubVPExtractor{modelID: "m1"},
			Thresholds:           voiceprint.DefaultMatchThresholds(),
			MaxSamplesPerSpeaker: 20,
			Timeout:              30 * time.Second,
		},
		Now: func() time.Time { return t0.Add(time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewWorker: %v", err)
	}
	if _, _, err := store.EnqueueVoiceprintJob(ctx, "s-short", "a-short", "backfill", t0); err != nil {
		t.Fatalf("EnqueueVoiceprintJob: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext zero-span backfill: ok=%v err=%v", ok, err)
	}

	statsAfter, err := store.CountVoiceprintStats(ctx, "m1")
	if err != nil {
		t.Fatalf("CountVoiceprintStats after: %v", err)
	}
	if statsAfter.PendingBackfillSessions != 0 {
		t.Fatalf("PendingBackfillSessions after zero-result backfill = %d, want 0 (infinite backfill loop!)", statsAfter.PendingBackfillSessions)
	}
}

func TestPreSummarizeVoiceprintRespectsDismissedAndRejectedSpeakerID(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	t0 := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	nowStr := t0.Format(time.RFC3339)
	aliceVec := []float32{1, 0, 0, 0}
	aliceBlob := voiceprint.EncodeVectorBlob(aliceVec)

	for _, tc := range []struct {
		name string
		seed func(ctx context.Context, tx *sql.Tx) error
	}{
		{
			name: "dismissed",
			seed: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO session_speakers (session_id, speaker_label, speaker_id, display_name, talk_duration_ms, turn_count, talk_ratio, resolution_source, confidence, confirmed_at, updated_at)
					VALUES ('s-target', 'spk_0', NULL, '', 6000, 1, 1.0, 'dismissed', 0, '', ?)
				`, nowStr)
				return err
			},
		},
		{
			name: "rejected-speaker-id",
			seed: func(ctx context.Context, tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `
					INSERT INTO edit_drafts (id, session_id, edit_type, payload_json, diff_preview, reason, status, source, base_snapshot, created_at, reviewed_at)
					VALUES ('d-rej', 's-target', 'rename_speaker', '{"speaker_label":"spk_0","display_name":"OldAlice","speaker_id":"spk-alice"}', 'spk_0 -> OldAlice', 'vp', 'rejected', 'voiceprint', '{"display_name":""}', ?, ?)
				`, nowStr, nowStr)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			tmpDir := t.TempDir()
			store, err := db.Open(ctx, filepath.Join(tmpDir, "prematch-human.db"))
			if err != nil {
				t.Fatalf("db.Open: %v", err)
			}
			defer store.Close()

			relPath := "archive/2026/12/prematch-human.wav"
			writeSyntheticWAV(t, ffmpegBin, filepath.Join(tmpDir, relPath), false, "8")

			if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO speakers (id, display_name, is_self, created_at, updated_at)
					VALUES ('spk-alice', 'Alice', 1, ?, ?)
				`, nowStr, nowStr); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO sessions (id, title, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
					VALUES
						('s-gal', 'gallery', 'offline_bean', ?, ?, 8000, 'done', ?, ?),
						('s-target', 'target', 'offline_bean', ?, ?, 8000, 'done', ?, ?)
				`, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr, nowStr); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
					VALUES ('a-target', 's-target', 'primary', 'offline_bean', 'mono_mixed', 'sha-target', 1024, ?, '{}', ?, ?, 8000, ?)
				`, relPath, nowStr, nowStr, nowStr); err != nil {
					return err
				}
				if err := db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
					ID: "e-gal-alice", SessionID: "s-gal", SpeakerID: "spk-alice", SpeakerLabel: "spk_0",
					SourceType: "offline_bean", ModelID: "m1", Dim: 4, VectorBlob: aliceBlob,
					SpeechMs: 8000, QualityScore: 0.95, Verified: true, CreatedAt: nowStr,
				}, 0); err != nil {
					return err
				}
				return tc.seed(ctx, tx)
			}); err != nil {
				t.Fatalf("seed %s: %v", tc.name, err)
			}

			ext := &stubVPExtractor{
				modelID: "m1",
				vectors: map[string][]float32{
					"spk_0": aliceVec,
				},
			}
			w, err := NewWorker(WorkerConfig{
				Store:     store,
				DataDir:   tmpDir,
				FFmpegBin: ffmpegBin,
				Voiceprint: VoiceprintConfig{
					Enabled:              true,
					ModelID:              "m1",
					Extractor:            ext,
					Thresholds:           voiceprint.DefaultMatchThresholds(),
					MaxSamplesPerSpeaker: 20,
					PreMatchTimeout:      5 * time.Second,
					Timeout:              30 * time.Second,
				},
			})
			if err != nil {
				t.Fatalf("NewWorker: %v", err)
			}
			sess, err := store.GetSession(ctx, "s-target")
			if err != nil {
				t.Fatalf("GetSession: %v", err)
			}
			assets, err := store.ListSessionAudioAssets(ctx, "s-target")
			if err != nil {
				t.Fatalf("ListSessionAudioAssets: %v", err)
			}
			segs := []db.TranscriptSegment{{
				SessionID: "s-target", AssetID: "a-target", Seq: 0,
				SpeakerLabel: "spk_0", Channel: "mixed", StartMs: 0, EndMs: 6000,
				Text: "大家好，开始今天的同步会。",
			}}

			res := w.runPreSummarizeVoiceprintMatch(ctx, sess, assets, segs)
			if len(res.displayNames) != 0 || res.hasSelf {
				t.Fatalf("%s: pre-match bypassed human decision: displayNames=%v hasSelf=%v", tc.name, res.displayNames, res.hasSelf)
			}
		})
	}
}
