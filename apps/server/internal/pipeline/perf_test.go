package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/provider"
)

func TestPerf30MinDualTrackPipeline(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()

	srcDir := t.TempDir()
	oggPath := filepath.Join(srcDir, "meeting-30min-dual.ogg")
	genCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=48000:d=1800,volume='lt(mod(t,20),8)':eval=frame",
		"-f", "lavfi", "-i", "sine=f=660:r=48000:d=1800,volume='gt(mod(t,20),10)':eval=frame",
		"-filter_complex", "[0:a][1:a]amerge=inputs=2[a]",
		"-map", "[a]",
		"-c:a", "libopus", "-b:a", "48k", "-vbr", "on", "-application", "audio", "-compression_level", "0", "-frame_duration", "60",
		oggPath,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("synthesize 30-min stereo ogg opus failed: %v (%s)", err, string(out))
	}

	oggInfo, err := os.Stat(oggPath)
	if err != nil {
		t.Fatalf("stat 30-min ogg: %v", err)
	}
	fHash, err := os.Open(oggPath)
	if err != nil {
		t.Fatalf("open 30-min ogg: %v", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, fHash); err != nil {
		_ = fHash.Close()
		t.Fatalf("hash 30-min ogg: %v", err)
	}
	_ = fHash.Close()
	oggSHA := hex.EncodeToString(h.Sum(nil))

	type segJSON struct {
		Start      float64 `json:"start"`
		End        float64 `json:"end"`
		Text       string  `json:"text"`
		Speaker    string  `json:"speaker,omitempty"`
		Confidence float64 `json:"confidence"`
	}
	leftSegs := make([]segJSON, 180)
	rightSegs := make([]segJSON, 180)
	for i := range 180 {
		baseSec := float64(i * 10)
		leftSegs[i] = segJSON{
			Start:      baseSec,
			End:        baseSec + 4.5,
			Text:       fmt.Sprintf("第%d轮同步：我们正在推进服务端云端转写流水线、单文件数据库以及低配主机性能优化方案。", i+1),
			Confidence: 0.96,
		}
		rightSegs[i] = segJSON{
			Start:      baseSec + 4.8,
			End:        baseSec + 9.4,
			Speaker:    fmt.Sprintf("SPEAKER_%02d", i%3),
			Text:       fmt.Sprintf("第%d轮反馈：收到，这边确认内存余弦检索和双轨声道拆分指标都满足预期。", i+1),
			Confidence: 0.94,
		}
	}
	leftResp, _ := json.Marshal(map[string]any{"segments": leftSegs})
	rightResp, _ := json.Marshal(map[string]any{"segments": rightSegs})

	vec512 := make([]float32, 512)
	for i := range vec512 {
		vec512[i] = float32(i%17) * 0.01
	}

	llmContent := `{
		"title_suggestion": "30分钟架构与性能压测评审",
		"summary": "团队完整评审了三十分钟双轨会议音频的云端转写、切块、向量化与统计入库流程。",
		"key_conclusions": ["单文件 SQLite WAL 写入稳定", "30 分钟双轨处理服务端开销低于 2 秒"],
		"tags": ["性能压测", "流水线"],
		"speaker_hints": [{"speaker_label": "spk_0", "display_name": "张三", "confidence": 0.92, "reason": "会议中自我介绍"}]
	}`
	llmResp, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": llmContent}},
		},
	})

	var (
		uploadMu    sync.Mutex
		uploadSizes = make(map[string]int64)
	)

	mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var (
				filename string
				fileSize int64
			)
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				n, _ := io.Copy(io.Discard, p)
				if p.FormName() == "file" {
					filename = p.FileName()
					fileSize = n
				}
				_ = p.Close()
			}
			uploadMu.Lock()
			uploadSizes[filename] = fileSize
			uploadMu.Unlock()
			if filename == "left.ogg" {
				_, _ = w.Write(leftResp)
			} else {
				_, _ = w.Write(rightResp)
			}
		case "/v1/embeddings":
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &req)
			data := make([]map[string]any, len(req.Input))
			for i := range req.Input {
				data[i] = map[string]any{
					"index":     i,
					"embedding": vec512,
				}
			}
			b, _ := json.Marshal(map[string]any{"model": req.Model, "data": data})
			_, _ = w.Write(b)
		case "/v1/chat/completions":
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = w.Write(llmResp)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer mockCloud.Close()

	asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "whisper-1", Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}
	emb, err := provider.NewOpenAICompatEmbedding(provider.OpenAICompatEmbeddingConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "text-embedding-3-small",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}
	llm, err := provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
		BaseURL: mockCloud.URL + "/v1", APIKey: "k", Model: "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	const trials = 3
	durations := make([]time.Duration, 0, trials)

	for trial := range trials {
		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("trial %d db.Open: %v", trial+1, err)
		}

		archiveRel := fmt.Sprintf("archive/2026/12/%s.ogg", oggSHA)
		archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
		if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
			_ = store.Close()
			t.Fatalf("mkdir archive: %v", err)
		}
		if err := os.Link(oggPath, archiveAbs); err != nil {
			srcF, openErr := os.Open(oggPath)
			if openErr != nil {
				_ = store.Close()
				t.Fatalf("open ogg: %v", openErr)
			}
			dstF, createErr := os.Create(archiveAbs)
			if createErr != nil {
				_ = srcF.Close()
				_ = store.Close()
				t.Fatalf("create archive ogg: %v", createErr)
			}
			_, copyErr := io.Copy(dstF, srcF)
			_ = srcF.Close()
			_ = dstF.Close()
			if copyErr != nil {
				_ = store.Close()
				t.Fatalf("copy ogg: %v", copyErr)
			}
		}

		now := db.FormatTimestamp(time.Now().UTC())
		sessID := fmt.Sprintf("perf-sess-%d", trial)
		assetID := fmt.Sprintf("perf-asset-%d", trial)
		jobID := fmt.Sprintf("perf-job-%d", trial)
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO sessions (id, title, source_type, source_app, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES (?, '', 'desktop_macos', 'tencent_meeting', ?, ?, 1800000, ?, 'queued', ?, ?)
		`, sessID, now, now, assetID, now, now); err != nil {
			_ = store.Close()
			t.Fatalf("insert session: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO audio_assets (
				id, session_id, role, source_type, source_app, channel_layout, sample_rate_hz, codec,
				started_at, ended_at, duration_ms, sha256, archive_sha256, byte_size, storage_path, meta_json, created_at
			) VALUES (?, ?, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 48000, 'ogg_opus', ?, ?, 1800000, ?, ?, ?, ?, '{}', ?)
		`, assetID, sessID, now, now, oggSHA, oggSHA, oggInfo.Size(), archiveRel, now); err != nil {
			_ = store.Close()
			t.Fatalf("insert asset: %v", err)
		}
		if _, err := store.Writer().ExecContext(ctx, `
			INSERT INTO jobs (id, session_id, asset_id, job_type, status, stage, attempts, max_attempts, created_at, updated_at)
			VALUES (?, ?, ?, 'transcribe', 'queued', 'ingested', 0, 3, ?, ?)
		`, jobID, sessID, assetID, now, now); err != nil {
			_ = store.Close()
			t.Fatalf("insert job: %v", err)
		}

		worker, err := NewWorker(WorkerConfig{
			Store:     store,
			DataDir:   dataDir,
			ASR:       asr,
			Embedding: emb,
			LLM:       llm,
		})
		if err != nil {
			_ = store.Close()
			t.Fatalf("NewWorker: %v", err)
		}

		start := time.Now()
		processed, err := worker.ProcessNext(ctx)
		elapsed := time.Since(start)
		if err != nil || !processed {
			_ = store.Close()
			t.Fatalf("trial %d ProcessNext = (%v, %v)", trial+1, processed, err)
		}

		segs, _ := store.ListTranscriptSegments(ctx, sessID)
		chunks, _ := store.ListSemanticChunks(ctx, sessID)
		if len(segs) != 360 || len(chunks) < 20 {
			_ = store.Close()
			t.Fatalf("trial %d unexpected output: segs=%d chunks=%d", trial+1, len(segs), len(chunks))
		}
		_ = store.Close()

		durations = append(durations, elapsed)
		uploadMu.Lock()
		leftSize := uploadSizes["left.ogg"]
		rightSize := uploadSizes["right.ogg"]
		uploadMu.Unlock()
		if leftSize <= 0 || rightSize <= 0 {
			t.Fatalf("trial %d expected both left.ogg and right.ogg uploaded, got sizes=%v", trial+1, uploadSizes)
		}
		const maxTrackBytes = 10 << 20
		if leftSize >= maxTrackBytes || rightSize >= maxTrackBytes {
			t.Fatalf("trial %d split Opus track exceeded 10 MiB: left=%d right=%d", trial+1, leftSize, rightSize)
		}
		t.Logf("30-min dual-track Opus trial %d: %v (input=%d bytes, left.ogg=%d bytes, right.ogg=%d bytes, segs=%d, chunks=%d)",
			trial+1, elapsed, oggInfo.Size(), leftSize, rightSize, len(segs), len(chunks))
	}

	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	median := sorted[len(sorted)/2]
	// Full-quality libopus (without -compression_level 0) encodes 2x30-min tracks in ~5-6s on laptop CPUs.
	const maxMedian = 10 * time.Second
	t.Logf("30-min dual-track Opus trials=%v median=%v (gate < %v, race=%v)", durations, median, maxMedian, raceDetectorEnabled)

	if raceDetectorEnabled {
		t.Logf("skipping strict %v wall-clock assertion under -race (median=%v)", maxMedian, median)
		return
	}
	if median >= maxMedian {
		t.Fatalf("performance gate FAILED: median %v >= %v (trials=%v)", median, maxMedian, durations)
	}
}

func TestPerf45MinMonoOpusASRClipSize(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	tmpDir := t.TempDir()

	// 1. Worst-case continuous 45-min pure sine wave.
	sineSrc := filepath.Join(tmpDir, "sine45m.ogg")
	genSine := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=16000:d=2700",
		"-ac", "1", "-ar", "16000", "-c:a", "libopus", "-b:a", "24k", "-vbr", "on", "-application", "audio", "-compression_level", "0", "-frame_duration", "60",
		sineSrc,
	)
	if out, err := genSine.CombinedOutput(); err != nil {
		t.Fatalf("generate 45-min sine ogg: %v (%s)", err, string(out))
	}
	sineClip := filepath.Join(tmpDir, "clip-sine45m.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", sineSrc, sineClip, 0, 2_700_000); err != nil {
		t.Fatalf("ExtractSpeechClipOpus sine 45m: %v", err)
	}
	sineInfo, err := os.Stat(sineClip)
	if err != nil {
		t.Fatalf("stat sine clip: %v", err)
	}

	// 2. Speech-like duty cycle (~45% active voice / 55% natural pauses) over 45 min.
	speechSrc := filepath.Join(tmpDir, "speech45m.ogg")
	genSpeech := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=300:r=16000:d=2700,volume='lt(mod(t,10),4.5)':eval=frame",
		"-ac", "1", "-ar", "16000", "-c:a", "libopus", "-b:a", "24k", "-vbr", "on", "-application", "audio", "-compression_level", "0", "-frame_duration", "60",
		speechSrc,
	)
	if out, err := genSpeech.CombinedOutput(); err != nil {
		t.Fatalf("generate 45-min speech-pattern ogg: %v (%s)", err, string(out))
	}
	speechClip := filepath.Join(tmpDir, "clip-speech45m.ogg")
	if err := ExtractSpeechClipOpus(ctx, "ffmpeg", speechSrc, speechClip, 0, 2_700_000); err != nil {
		t.Fatalf("ExtractSpeechClipOpus speech 45m: %v", err)
	}
	speechInfo, err := os.Stat(speechClip)
	if err != nil {
		t.Fatalf("stat speech clip: %v", err)
	}

	const (
		maxSineBytes   = 15 << 20
		maxSpeechBytes = 10 << 20
	)
	t.Logf("45-min mono Opus ASR clip sizes: worst_case_sine=%d bytes (%.2f MiB, gate <= 15 MiB), speech_pattern=%d bytes (%.2f MiB, gate <= 10 MiB)",
		sineInfo.Size(), float64(sineInfo.Size())/(1024*1024),
		speechInfo.Size(), float64(speechInfo.Size())/(1024*1024))
	if sineInfo.Size() > maxSineBytes {
		t.Fatalf("45-min sine Opus clip size %d > %d bytes", sineInfo.Size(), maxSineBytes)
	}
	if speechInfo.Size() > maxSpeechBytes {
		t.Fatalf("45-min speech Opus clip size %d > %d bytes", speechInfo.Size(), maxSpeechBytes)
	}
}
