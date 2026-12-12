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

	// Synthesize a real 30-minute (1800s) dual-track 16kHz stereo PCM WAV once and reuse across 3 trials.
	srcDir := t.TempDir()
	wavPath := filepath.Join(srcDir, "meeting-30min-dual.wav")
	genCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "anullsrc=r=16000:cl=stereo",
		"-t", "1800",
		"-c:a", "pcm_s16le",
		wavPath,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("synthesize 30-min stereo wav failed: %v (%s)", err, string(out))
	}

	wavInfo, err := os.Stat(wavPath)
	if err != nil {
		t.Fatalf("stat 30-min wav: %v", err)
	}
	fHash, err := os.Open(wavPath)
	if err != nil {
		t.Fatalf("open 30-min wav: %v", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, fHash); err != nil {
		_ = fHash.Close()
		t.Fatalf("hash 30-min wav: %v", err)
	}
	_ = fHash.Close()
	wavSHA := hex.EncodeToString(h.Sum(nil))

	// Pre-build realistic 30-minute Chinese ASR payloads (~180 segments per track, ~360 total).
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

	// Pre-build a 512-dim float32 embedding vector for realistic SQLite BLOB persistence sizing.
	vec512 := make([]float32, 512)
	for i := range vec512 {
		vec512[i] = float32(i%17) * 0.01
	}

	llmContent := `{
		"title_suggestion": "30分钟架构与性能压测评审",
		"summary": "团队完整评审了三十分钟双轨会议音频的云端转写、切块、向量化与统计入库流程。",
		"key_conclusions": ["单文件 SQLite WAL 写入稳定", "30 分钟双轨处理服务端开销低于 2 秒"],
		"action_items": [{"task": "合并 PR-6 服务端云端流水线", "owner": "张三", "deadline": "本周"}],
		"tags": ["性能压测", "流水线"],
		"speaker_hints": [{"speaker_label": "spk_0", "display_name": "张三", "confidence": 0.92, "reason": "会议中自我介绍"}]
	}`
	llmResp, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"message": map[string]any{"content": llmContent}},
		},
	})

	// Local zero-latency mock cloud server.
	mockCloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			// Drain streaming multipart body efficiently without buffering 57MB in RAM.
			mr, err := r.MultipartReader()
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var filename string
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if p.FormName() == "file" {
					filename = p.FileName()
				}
				_, _ = io.Copy(io.Discard, p)
				_ = p.Close()
			}
			if filename == "left.wav" {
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

		// Place archive file directly (hardlink/copy into dataDir/archive/...) and seed session/asset/job.
		archiveRel := fmt.Sprintf("archive/2026/12/%s.wav", wavSHA)
		archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
		if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
			_ = store.Close()
			t.Fatalf("mkdir archive: %v", err)
		}
		if err := os.Link(wavPath, archiveAbs); err != nil {
			// Fallback copy if cross-device.
			srcF, openErr := os.Open(wavPath)
			if openErr != nil {
				_ = store.Close()
				t.Fatalf("open wav: %v", openErr)
			}
			dstF, createErr := os.Create(archiveAbs)
			if createErr != nil {
				_ = srcF.Close()
				_ = store.Close()
				t.Fatalf("create archive wav: %v", createErr)
			}
			_, copyErr := io.Copy(dstF, srcF)
			_ = srcF.Close()
			_ = dstF.Close()
			if copyErr != nil {
				_ = store.Close()
				t.Fatalf("copy wav: %v", copyErr)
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
				started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at
			) VALUES (?, ?, 'primary', 'desktop_macos', 'tencent_meeting', 'dual_me_remote', 16000, 'wav', ?, ?, 1800000, ?, ?, ?, '{}', ?)
		`, assetID, sessID, now, now, wavSHA, wavInfo.Size(), archiveRel, now); err != nil {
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
		t.Logf("30-min dual-track WAV trial %d: %v (size=%d bytes, segs=%d, chunks=%d)", trial+1, elapsed, wavInfo.Size(), len(segs), len(chunks))
	}

	sorted := slices.Clone(durations)
	slices.Sort(sorted)
	median := sorted[len(sorted)/2]
	t.Logf("30-min dual-track WAV trials=%v median=%v (gate < 2.0s)", durations, median)

	if median >= 2*time.Second {
		t.Fatalf("performance gate FAILED: median %v >= 2.0s (trials=%v)", median, durations)
	}
}
