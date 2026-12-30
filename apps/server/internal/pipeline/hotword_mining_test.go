package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	json "encoding/json/v2"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestExtractHotwordCandidatesFromDiff(t *testing.T) {
	// Multi-term fix inside one sentence splits cleanly into separate candidates.
	got := ExtractHotwordCandidatesFromDiff(
		"今天我们一起讨论了太瑞和欧神贝斯的性能优化方案。",
		"今天我们一起讨论了Tauri和OceanBase的性能优化方案。",
	)
	if len(got) != 2 {
		t.Fatalf("expected 2 candidates, got %+v", got)
	}
	if got[0].From != "太瑞" || got[0].To != "Tauri" || got[1].From != "欧神贝斯" || got[1].To != "OceanBase" {
		t.Fatalf("unexpected multi-term diff candidates: %+v", got)
	}

	// Partial ASCII typo expands to full word boundary.
	asciiGot := ExtractHotwordCandidatesFromDiff("我们在用Taury打包桌面端", "我们在用Tauri打包桌面端")
	if len(asciiGot) != 1 || asciiGot[0].From != "Taury" || asciiGot[0].To != "Tauri" {
		t.Fatalf("expected full ASCII token expansion, got %+v", asciiGot)
	}

	// Whole-sentence rewrite must be filtered out.
	rewrite := ExtractHotwordCandidatesFromDiff(
		"今天天气还不错我们准备去公园散步然后吃午饭。",
		"本周架构评审确定迁移到新的分布式存储集群并下线旧节点。",
	)
	if len(rewrite) != 0 {
		t.Fatalf("expected whole-sentence rewrite to yield 0 candidates, got %+v", rewrite)
	}

	// Pure punctuation/stopword change must be filtered out.
	punct := ExtractHotwordCandidatesFromDiff("好的，我们明天见。", "好的！我们明天见！")
	if len(punct) != 0 {
		t.Fatalf("expected punctuation-only diff to yield 0 candidates, got %+v", punct)
	}

	// Single-character Chinese homophone fixes inside proper nouns must be mined cleanly without sentence noise.
	hanCases := []struct {
		before, after, wantFrom, wantTo string
	}{
		{"请确认飞书秒记的星火协议。", "请确认飞书妙记的星火协议。", "飞书秒记", "飞书妙记"},
		{"我们用腾迅会议开会", "我们用腾讯会议开会", "腾迅会议", "腾讯会议"},
		{"今天和萌结一起评审", "今天和萌姐一起评审", "萌结", "萌姐"},
		{"飞书秒记", "飞书妙记", "飞书秒记", "飞书妙记"},
	}
	for _, tc := range hanCases {
		gotHan := ExtractHotwordCandidatesFromDiff(tc.before, tc.after)
		if len(gotHan) != 1 || gotHan[0].From != tc.wantFrom || gotHan[0].To != tc.wantTo {
			t.Errorf("ExtractHotwordCandidatesFromDiff(%q, %q) = %+v, want [%s -> %s]", tc.before, tc.after, gotHan, tc.wantFrom, tc.wantTo)
		}
	}
	// Single-char verb/casual fix bounded by particles must NOT produce noisy candidates.
	if noisy := ExtractHotwordCandidatesFromDiff("好的，我马上改。", "好的，我马上搞。"); len(noisy) != 0 {
		t.Fatalf("expected casual 1-char edit to yield 0 candidates, got %+v", noisy)
	}
}

func ingestWAVBytes(t *testing.T, ctx context.Context, ing *ingest.Service, wavBytes []byte, filename, sourceType, layout string, startedAt time.Time, durMs int64) ingest.Result {
	t.Helper()
	sum := sha256.Sum256(wavBytes)
	meta := ingest.Meta{
		SchemaVersion: ingest.SchemaVersion,
		SourceType:    sourceType,
		ChannelLayout: layout,
		Codec:         "wav",
		SampleRateHz:  new(16000),
		StartedAt:     startedAt.Format(time.RFC3339),
		EndedAt:       startedAt.Add(time.Duration(durMs) * time.Millisecond).Format(time.RFC3339),
		DurationMs:    new(durMs),
		SHA256:        hex.EncodeToString(sum[:]),
	}
	res, err := ing.IngestStream(ctx, meta, filename, bytes.NewReader(wavBytes))
	if err != nil {
		t.Fatalf("IngestStream(%s): %v", filename, err)
	}
	return res
}

func TestWorkerSelfParticipatedDualTrackAndMonoVoiceprint(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()

	// Part A: Dual-track recording with silent left channel -> self_participated = false.
	t.Run("dual_track_left_silent_folds", func(t *testing.T) {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		ing, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}

		// Generate stereo WAV where left channel is silence and right channel has a 660Hz tone.
		wavPath := filepath.Join(t.TempDir(), "dual-left-silent.wav")
		cmd := exec.CommandContext(ctx, ffmpegBin,
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono:d=3",
			"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=16000:duration=3",
			"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
			"-map", "[a]", "-ar", "16000", "-c:a", "pcm_s16le", wavPath,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("generate dual silent-left wav: %v: %s", err, string(out))
		}
		wavBytes, err := os.ReadFile(wavPath)
		if err != nil {
			t.Fatalf("read wav: %v", err)
		}

		now := time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)
		res := ingestWAVBytes(t, ctx, ing, wavBytes, "dual-left-silent.wav", "desktop_macos", "dual_me_remote", now, 3000)

		w, err := NewWorker(WorkerConfig{
			Store:   store,
			DataDir: dataDir,
			ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
				return []provider.ASRSegment{
					{StartMs: 200, EndMs: 2600, Speaker: "spk_0", Text: "远端参会人发言讨论架构。"},
				}, nil
			}},
			LLM: fakeLLM{fn: func(_ context.Context, _ provider.SummarizeRequest) (provider.SummarizeResult, error) {
				return provider.SummarizeResult{
					Kind:    "meeting",
					Summary: "远端讨论。",
					SpeakerHints: []provider.SpeakerHint{
						{SpeakerLabel: "spk_0", DisplayName: "萌姐", Confidence: 0.87, Reason: "自报姓名"},
					},
				}, nil
			}},
			Now: func() time.Time { return now.Add(time.Minute) },
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		if ok, err := w.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext = (%v, %v)", ok, err)
		}

		sess, err := store.GetSession(ctx, res.SessionID)
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		if sess.SelfParticipated {
			t.Fatalf("dual-track with silent left channel must set self_participated=false")
		}

		// Also verify Summarize persisted SpeakerHint.Confidence in rename_speaker draft payload_json!
		var payloadJSON string
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT payload_json FROM edit_drafts WHERE session_id = ? AND edit_type = 'rename_speaker' LIMIT 1
		`, res.SessionID).Scan(&payloadJSON); err != nil {
			t.Fatalf("query rename_speaker draft: %v", err)
		}
		var payload voiceprint.RenameSpeakerDraftPayload
		if err := json.Unmarshal([]byte(payloadJSON), &payload); err != nil {
			t.Fatalf("unmarshal rename_speaker payload: %v", err)
		}
		if payload.DisplayName != "萌姐" || payload.Confidence != 0.87 {
			t.Fatalf("rename_speaker draft payload = %+v, want DisplayName=萌姐 Confidence=0.87", payload)
		}
	})

	// Part B: Mono recording with voiceprint — stays true without [我] gallery, flips to false once [我] gallery exists.
	t.Run("mono_voiceprint_requires_self_gallery", func(t *testing.T) {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		ing, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}

		now := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
		wavPath1 := filepath.Join(t.TempDir(), "mono1.wav")
		writeSyntheticWAV(t, ffmpegBin, wavPath1, false, "12")
		wav1, _ := os.ReadFile(wavPath1)

		resNoGallery := ingestWAVBytes(t, ctx, ing, wav1, "mono1.wav", "offline_bean", "mono_mixed", now, 12000)

		ext := &stubVPExtractor{
			modelID: "wespeaker-v1",
			vectors: map[string][]float32{
				"spk_0": {0, 1, 0, 0},
			},
		}

		w, err := NewWorker(WorkerConfig{
			Store:   store,
			DataDir: dataDir,
			ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
				return []provider.ASRSegment{
					{StartMs: 200, EndMs: 11000, Speaker: "spk_0", Text: "这是一段单轨离线录音内容。"},
				}, nil
			}},
			Voiceprint: VoiceprintConfig{
				Enabled:   true,
				ModelID:   "wespeaker-v1",
				Extractor: ext,
			},
			Now: func() time.Time { return now.Add(time.Minute) },
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}

		// Run transcribe + voiceprint job for session 1 (no [我] gallery yet).
		for range 2 {
			if ok, err := w.ProcessNext(ctx); err != nil || !ok {
				t.Fatalf("ProcessNext s1 = (%v, %v)", ok, err)
			}
		}
		sess1, err := store.GetSession(ctx, resNoGallery.SessionID)
		if err != nil {
			t.Fatalf("GetSession s1: %v", err)
		}
		if !sess1.SelfParticipated {
			t.Fatalf("mono session without verified [我] gallery MUST stay self_participated=true")
		}

		// Enroll a verified [我] voiceprint embedding in gallery.
		vecSelf, _ := voiceprint.NormalizeL2([]float32{1, 0, 0, 0})
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, db.FormatTimestamp(now))
			if err != nil {
				return err
			}
			return db.UpsertSpeakerEmbeddingTx(ctx, tx, db.SpeakerEmbedding{
				ID: "emb-self-enrolled", SpeakerID: selfSpk.ID, SessionID: resNoGallery.SessionID,
				SpeakerLabel: db.SelfSpeakerLabel, SourceType: "desktop_macos", ModelID: "wespeaker-v1",
				Dim: 4, VectorBlob: voiceprint.EncodeVectorBlob(vecSelf),
				SpeechMs: 12000, QualityScore: 0.95, Verified: true, CreatedAt: db.FormatTimestamp(now),
			}, 10)
		}); err != nil {
			t.Fatalf("enroll self gallery: %v", err)
		}

		// Ingest a second mono session whose speaker vector is orthogonal to [我] -> self_participated=false!
		wavPath2 := filepath.Join(t.TempDir(), "mono2.wav")
		writeSyntheticWAV(t, ffmpegBin, wavPath2, false, "13")
		wav2, _ := os.ReadFile(wavPath2)
		resWithGallery := ingestWAVBytes(t, ctx, ing, wav2, "mono2.wav", "offline_bean", "mono_mixed", now.Add(time.Hour), 13000)
		for range 2 {
			if ok, err := w.ProcessNext(ctx); err != nil || !ok {
				t.Fatalf("ProcessNext s2 = (%v, %v)", ok, err)
			}
		}
		sess2, err := store.GetSession(ctx, resWithGallery.SessionID)
		if err != nil {
			t.Fatalf("GetSession s2: %v", err)
		}
		if sess2.SelfParticipated {
			t.Fatalf("mono session after voiceprint completion with [我] gallery and self_talk_ms==0 must be self_participated=false")
		}
	})

	// Part C (P1 regression): Mono recording with [我] gallery where extractor returns insufficient_speech
	// or low_consistency MUST NOT false-fold to self_participated=false.
	t.Run("mono_voiceprint_degraded_status_never_false_folds", func(t *testing.T) {
		for _, status := range []string{voiceprint.StatusInsufficientSpeech, voiceprint.StatusLowConsistency} {
			t.Run(status, func(t *testing.T) {
				dataDir := t.TempDir()
				store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
				if err != nil {
					t.Fatalf("db.Open: %v", err)
				}
				t.Cleanup(func() { _ = store.Close() })
				logger := slog.New(slog.NewTextHandler(io.Discard, nil))
				ing, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
				if err != nil {
					t.Fatalf("ingest.NewService: %v", err)
				}

				now := time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)
				// Enroll verified [我] voiceprint gallery up front.
				vecSelf, _ := voiceprint.NormalizeL2([]float32{1, 0, 0, 0})
				if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
					selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, db.FormatTimestamp(now))
					if err != nil {
						return err
					}
					_, err = tx.ExecContext(ctx, `
						INSERT INTO speaker_embeddings (
							id, speaker_id, session_id, speaker_label, source_type, model_id,
							dim, vector_blob, speech_ms, quality_score, verified,
							sample_start_ms, sample_end_ms, created_at
						) VALUES ('emb-self-global', ?, NULL, ?, 'desktop_macos', 'wespeaker-v1', 4, ?, 12000, 0.95, 1, 0, 0, ?)
					`, selfSpk.ID, db.SelfSpeakerLabel, voiceprint.EncodeVectorBlob(vecSelf), db.FormatTimestamp(now))
					return err
				}); err != nil {
					t.Fatalf("seed self gallery: %v", err)
				}

				wavPath := filepath.Join(t.TempDir(), "mono-degraded.wav")
				writeSyntheticWAV(t, ffmpegBin, wavPath, false, "12")
				wavBytes, _ := os.ReadFile(wavPath)
				res := ingestWAVBytes(t, ctx, ing, wavBytes, "mono-degraded.wav", "offline_bean", "mono_mixed", now, 12000)

				degradedExt := degradedVPExtractor{modelID: "wespeaker-v1", status: status}
				w, err := NewWorker(WorkerConfig{
					Store:   store,
					DataDir: dataDir,
					ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
						return []provider.ASRSegment{
							{StartMs: 200, EndMs: 5000, Speaker: "spk_0", Text: "远端讨论了一段需求。"},
							{StartMs: 5200, EndMs: 11000, Speaker: "spk_1", Text: "机主在嘈杂环境里补充了两句。"},
						}, nil
					}},
					Voiceprint: VoiceprintConfig{
						Enabled:   true,
						ModelID:   "wespeaker-v1",
						Extractor: degradedExt,
					},
					Now: func() time.Time { return now.Add(time.Minute) },
				})
				if err != nil {
					t.Fatalf("NewWorker: %v", err)
				}
				for range 2 {
					if ok, err := w.ProcessNext(ctx); err != nil || !ok {
						t.Fatalf("ProcessNext = (%v, %v)", ok, err)
					}
				}

				sess, err := store.GetSession(ctx, res.SessionID)
				if err != nil {
					t.Fatalf("GetSession: %v", err)
				}
				if !sess.SelfParticipated {
					t.Fatalf("mono session with %s speaker MUST conservatively stay self_participated=true", status)
				}
				var attemptStage string
				if err := store.Reader().QueryRowContext(ctx, `
					SELECT stage FROM voiceprint_attempts WHERE session_id = ? AND model_id = 'wespeaker-v1'
				`, res.SessionID).Scan(&attemptStage); err != nil {
					t.Fatalf("query voiceprint_attempts: %v", err)
				}
				if attemptStage != "done_partial" {
					t.Fatalf("voiceprint_attempts.stage = %q, want done_partial", attemptStage)
				}
			})
		}
	})

	t.Run("mono_voiceprint_pending_self_draft_never_false_folds", func(t *testing.T) {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		ing, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}

		now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
		vecSelf, _ := voiceprint.NormalizeL2([]float32{1, 0, 0, 0})
		vecColleague, _ := voiceprint.NormalizeL2([]float32{0, 1, 0, 0})
		if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
			selfSpk, err := db.EnsureSelfSpeakerTx(ctx, tx, db.FormatTimestamp(now))
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO speakers (id, display_name, is_self, notes, created_at, updated_at)
				VALUES ('spk-colleague', '齐升', 0, '', ?, ?)
			`, db.FormatTimestamp(now), db.FormatTimestamp(now)); err != nil {
				return err
			}
			for _, row := range []struct {
				id, spkID, lbl string
				vec            []float32
			}{
				{"emb-self-seed", selfSpk.ID, db.SelfSpeakerLabel, vecSelf},
				{"emb-coll-seed", "spk-colleague", "spk_1", vecColleague},
			} {
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO speaker_embeddings (
						id, speaker_id, session_id, speaker_label, source_type, model_id,
						dim, vector_blob, speech_ms, quality_score, verified,
						sample_start_ms, sample_end_ms, created_at
					) VALUES (?, ?, NULL, ?, 'offline_bean', 'wespeaker-v1', 4, ?, 20000, 0.95, 1, 0, 0, ?)
				`, row.id, row.spkID, row.lbl, voiceprint.EncodeVectorBlob(row.vec), db.FormatTimestamp(now)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatalf("seed gallery: %v", err)
		}

		wavPath := filepath.Join(t.TempDir(), "mono-lunch.wav")
		writeSyntheticWAV(t, ffmpegBin, wavPath, false, "14")
		wavBytes, _ := os.ReadFile(wavPath)
		res := ingestWAVBytes(t, ctx, ing, wavBytes, "mono-lunch.wav", "offline_bean", "mono_mixed", now, 14000)

		// spk_0 scores ~0.62 against [我] (below 0.72 auto-bind -> pending_review draft -> [我]);
		// spk_1 scores ~0.85 against colleague. All speakers succeed -> attempt stage = 'done'.
		vecSelfDraft, _ := voiceprint.NormalizeL2([]float32{0.62, 0.20, 0.7587, 0})
		vecCollMatch, _ := voiceprint.NormalizeL2([]float32{0.10, 0.85, 0.5172, 0})
		ext := customMapVPExtractor{
			modelID: "wespeaker-v1",
			byLabel: map[string][]float32{
				"spk_0": vecSelfDraft,
				"spk_1": vecCollMatch,
			},
		}

		w, err := NewWorker(WorkerConfig{
			Store:   store,
			DataDir: dataDir,
			ASR: fakeASR{fn: func(_ context.Context, _ provider.ASRRequest) ([]provider.ASRSegment, error) {
				return []provider.ASRSegment{
					{StartMs: 200, EndMs: 6500, Speaker: "spk_0", Text: "点个乾隆白菜吧，顺便聊聊团队安排。"},
					{StartMs: 7000, EndMs: 13500, Speaker: "spk_1", Text: "行啊，我再加两个菜。"},
				}, nil
			}},
			Voiceprint: VoiceprintConfig{
				Enabled:   true,
				ModelID:   "wespeaker-v1",
				Extractor: ext,
			},
			Now: func() time.Time { return now.Add(time.Minute) },
		})
		if err != nil {
			t.Fatalf("NewWorker: %v", err)
		}
		for range 2 {
			if ok, err := w.ProcessNext(ctx); err != nil || !ok {
				t.Fatalf("ProcessNext = (%v, %v)", ok, err)
			}
		}

		var attemptStage string
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT stage FROM voiceprint_attempts WHERE session_id = ? AND model_id = 'wespeaker-v1'
		`, res.SessionID).Scan(&attemptStage); err != nil {
			t.Fatalf("query voiceprint_attempts: %v", err)
		}
		if attemptStage != "done" {
			t.Fatalf("voiceprint_attempts.stage = %q, want done", attemptStage)
		}
		var pendingSelfDrafts int
		if err := store.Reader().QueryRowContext(ctx, `
			SELECT COUNT(*) FROM edit_drafts
			WHERE session_id = ? AND edit_type = 'rename_speaker' AND status = 'pending_review'
			  AND json_extract(payload_json, '$.display_name') = '我'
		`, res.SessionID).Scan(&pendingSelfDrafts); err != nil {
			t.Fatalf("count pending self drafts: %v", err)
		}
		if pendingSelfDrafts != 1 {
			t.Fatalf("pendingSelfDrafts = %d, want 1", pendingSelfDrafts)
		}
		sess, err := store.GetSession(ctx, res.SessionID)
		if err != nil {
			t.Fatalf("GetSession: %v", err)
		}
		if !sess.SelfParticipated {
			t.Fatal("mono session with completed voiceprint and pending -> [我] draft MUST stay self_participated=true")
		}
	})
}

type customMapVPExtractor struct {
	modelID string
	byLabel map[string][]float32
}

func (c customMapVPExtractor) Extract(_ context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	results := make([]voiceprint.EmbedResult, 0, len(slices))
	for _, sl := range slices {
		vec := c.byLabel[sl.SpeakerLabel]
		results = append(results, voiceprint.EmbedResult{
			SpeakerLabel: sl.SpeakerLabel,
			Status:       voiceprint.StatusOK,
			Vector:       vec,
			SpeechMs:     6000,
			WindowCount:  2,
			QualityScore: 0.9,
		})
	}
	return voiceprint.ExtractResponse{ModelID: c.modelID, Dim: 4, Results: results}, nil
}

func (c customMapVPExtractor) Health(_ context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: c.modelID, Message: "ok"}
}

type degradedVPExtractor struct {
	modelID string
	status  string
}

func (d degradedVPExtractor) Extract(_ context.Context, slices []voiceprint.SliceInput) (voiceprint.ExtractResponse, error) {
	vecRemote, _ := voiceprint.NormalizeL2([]float32{0, 1, 0, 0})
	results := make([]voiceprint.EmbedResult, 0, len(slices))
	for _, sl := range slices {
		if sl.SpeakerLabel == "spk_0" {
			results = append(results, voiceprint.EmbedResult{
				SpeakerLabel: sl.SpeakerLabel,
				Status:       voiceprint.StatusOK,
				Vector:       vecRemote,
				SpeechMs:     8000,
				WindowCount:  2,
				QualityScore: 0.9,
			})
			continue
		}
		results = append(results, voiceprint.EmbedResult{
			SpeakerLabel: sl.SpeakerLabel,
			Status:       d.status,
			SpeechMs:     900,
			QualityScore: 0.1,
		})
	}
	return voiceprint.ExtractResponse{ModelID: d.modelID, Dim: 4, Results: results}, nil
}

func (d degradedVPExtractor) Health(_ context.Context) voiceprint.HealthStatus {
	return voiceprint.HealthStatus{OK: true, Mode: "cli", ModelID: d.modelID, Message: "ok"}
}
