package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func writeTempAudioFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatalf("write temp audio: %v", err)
	}
	return p
}

func TestOpenAICompatASRVerboseAndDiarizedFixtures(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "meeting.wav", []byte("RIFFfakewavpayload"))

	var (
		gotAuth    string
		gotModel   string
		gotFormat  string
		gotLang    string
		gotContent string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotModel = r.FormValue("model")
		gotFormat = r.FormValue("response_format")
		gotLang = r.FormValue("language")
		f, _, err := r.FormFile("file")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defer f.Close()
		raw, _ := io.ReadAll(f)
		gotContent = string(raw)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"text": "今天我们先过一下三季度架构评审。好的，我来同步一下服务端进度。",
			"segments": [
				{"id": 0, "start": 0.15, "end": 3.40, "text": "今天我们先过一下三季度架构评审。", "speaker": "SPEAKER_00", "avg_logprob": -0.12},
				{"id": 1, "start": 3.50, "end": 4.00, "text": "   "},
				{"id": 2, "start": 4.25, "end": 8.10, "text": "好的，我来同步一下服务端进度。", "speaker": "SPEAKER_01", "confidence": 0.94}
			]
		}`))
	}))
	defer srv.Close()

	asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL:  srv.URL + "/v1",
		APIKey:   "sk-test-123",
		Model:    "whisper-1",
		Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	segs, err := asr.Transcribe(ctx, ASRRequest{AudioPath: audioPath, Diarize: true})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if gotAuth != "Bearer sk-test-123" || gotModel != "whisper-1" || gotFormat != "verbose_json" || gotLang != "zh" {
		t.Fatalf("unexpected request fields: auth=%q model=%q format=%q lang=%q", gotAuth, gotModel, gotFormat, gotLang)
	}
	if gotContent != "RIFFfakewavpayload" {
		t.Fatalf("uploaded payload = %q", gotContent)
	}
	if len(segs) != 2 {
		t.Fatalf("len(segs) = %d, want 2", len(segs))
	}
	if segs[0].StartMs != 150 || segs[0].EndMs != 3400 || segs[0].Speaker != "SPEAKER_00" || segs[0].Confidence <= 0.8 {
		t.Fatalf("unexpected seg[0]: %+v", segs[0])
	}
	if segs[1].StartMs != 4250 || segs[1].EndMs != 8100 || segs[1].Speaker != "SPEAKER_01" || segs[1].Confidence != 0.94 {
		t.Fatalf("unexpected seg[1]: %+v", segs[1])
	}

	diarizeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		if r.FormValue("response_format") != "diarized_json" {
			http.Error(w, "expected diarized_json", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{
			"segments": [
				{"id": "seg_a", "start": 1.0, "end": 2.5, "text": "张总下午好。", "speaker": "A"}
			]
		}`))
	}))
	defer diarizeSrv.Close()

	diarizeASR, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: diarizeSrv.URL,
		APIKey:  "sk-diarize",
		Model:   "gpt-4o-transcribe-diarize",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR diarize: %v", err)
	}
	dSegs, err := diarizeASR.Transcribe(ctx, ASRRequest{AudioPath: audioPath, Diarize: true})
	if err != nil {
		t.Fatalf("diarize Transcribe: %v", err)
	}
	if len(dSegs) != 1 || dSegs[0].Speaker != "A" || dSegs[0].Text != "张总下午好。" {
		t.Fatalf("unexpected diarize segments: %+v", dSegs)
	}
}

func TestDeepgramASRChineseUtterancesFixture(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "remote.wav", []byte("RIFFdeepgramwav"))

	var gotQuery string
	var gotAuth string
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/listen" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		_, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"metadata": {"duration": 12.5},
			"results": {
				"utterances": [
					{"start": 0.42, "end": 4.18, "confidence": 0.97, "transcript": "李明，你那边 SQLite 性能压测结果怎么样？", "speaker": 0},
					{"start": 4.50, "end": 9.25, "confidence": 0.95, "transcript": "单文件 WAL 模式下三十分钟录音处理不到一秒。", "speaker": 1}
				]
			}
		}`))
	}))
	defer srv.Close()

	dg, err := NewDeepgramASR(DeepgramASRConfig{
		BaseURL:  srv.URL,
		APIKey:   "dg-secret",
		Model:    "nova-3",
		Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewDeepgramASR: %v", err)
	}

	segs, err := dg.Transcribe(ctx, ASRRequest{AudioPath: audioPath, Diarize: true})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if gotAuth != "Token dg-secret" || gotCT != "audio/wav" {
		t.Fatalf("unexpected headers: auth=%q ct=%q", gotAuth, gotCT)
	}
	for _, want := range []string{"diarize=true", "utterances=true", "smart_format=true", "language=zh", "model=nova-3"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	if len(segs) != 2 {
		t.Fatalf("len(segs) = %d, want 2", len(segs))
	}
	if segs[0].Speaker != "spk_0" || segs[0].StartMs != 420 || segs[0].EndMs != 4180 {
		t.Fatalf("unexpected seg[0]: %+v", segs[0])
	}
	if segs[1].Speaker != "spk_1" || segs[1].StartMs != 4500 || segs[1].EndMs != 9250 {
		t.Fatalf("unexpected seg[1]: %+v", segs[1])
	}
}

func TestOpenAICompatEmbeddingBatchSortingAndValidation(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		calls.Add(1)
		var req openAIEmbeddingRequest
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		type item struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i := range req.Input {
			rev := len(req.Input) - 1 - i
			data[i] = item{
				Index:     rev,
				Embedding: []float32{float32(len([]rune(req.Input[rev]))), 0.25, -0.5, 1.0},
			}
		}
		respBytes, _ := json.Marshal(map[string]any{
			"model": req.Model,
			"data":  data,
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
		BaseURL:   srv.URL + "/v1",
		APIKey:    "sk-emb",
		Model:     "text-embedding-3-small",
		BatchSize: 2,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}

	inputs := []string{"甲", "乙丙", "丁戊己", "庚辛壬癸", "子丑寅卯辰"}
	res, err := emb.Embed(ctx, inputs)
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("batch HTTP calls = %d, want 3", calls.Load())
	}
	if res.Dim != 4 || len(res.Vectors) != len(inputs) {
		t.Fatalf("unexpected embedding result: dim=%d count=%d", res.Dim, len(res.Vectors))
	}
	for i, text := range inputs {
		wantFirst := float32(len([]rune(text)))
		if res.Vectors[i][0] != wantFirst {
			t.Errorf("vector[%d][0] = %v, want %v (misaligned index sort)", i, res.Vectors[i][0], wantFirst)
		}
	}
}

func TestOpenAICompatLLMStructuredChineseJSONFixture(t *testing.T) {
	ctx := t.Context()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		content := "```json\n" + `{
			"title_suggestion": "Q3 服务端语音流水线评审",
			"summary": "会议明确了服务端采用纯云端 API 与单文件 SQLite 方案，并在低配 VPS 上控制并发。",
			"key_conclusions": ["采用单文件 SQLite WAL 模式", "双轨录音先拆声道再送云端转写"],
			"tags": ["架构评审", "SQLite", "架构评审"],
			"speaker_hints": [
				{"speaker_label": "spk_0", "display_name": "张三", "confidence": 0.92, "reason": "我方称呼 spk_0 为张总且对方自我介绍为张三"},
				{"speaker_label": "[我]", "display_name": "本人", "confidence": 0.99, "reason": "should be filtered"}
			]
		}` + "\n```"
		respBytes, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"content": content}},
			},
		})
		_, _ = w.Write(respBytes)
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-llm",
		Model:   "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	res, err := llm.Summarize(ctx, SummarizeRequest{
		SourceType: "desktop_macos",
		SourceApp:  "tencent_meeting",
		DurationMs: 120000,
		Speakers:   []string{"[我]", "spk_0"},
		Lines: []TranscriptLine{
			{Speaker: "[我]", StartMs: 0, EndMs: 2500, Text: "张总您好，我们开始今天的服务端流水线评审。"},
			{Speaker: "spk_0", StartMs: 2600, EndMs: 6000, Text: "大家好，我是张三，建议用单文件 SQLite。"},
		},
	})
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if res.TitleSuggestion != "Q3 服务端语音流水线评审" {
		t.Errorf("TitleSuggestion = %q", res.TitleSuggestion)
	}
	if len(res.KeyConclusions) != 2 {
		t.Fatalf("unexpected conclusions: %+v", res)
	}
	if len(res.Tags) != 2 {
		t.Fatalf("expected deduplicated tags, got %v", res.Tags)
	}
	if len(res.SpeakerHints) != 1 || res.SpeakerHints[0].SpeakerLabel != "spk_0" || res.SpeakerHints[0].DisplayName != "张三" {
		t.Fatalf("expected [我] filtered and spk_0 preserved, got %+v", res.SpeakerHints)
	}

	promptWithWallClock := buildSummarizeUserPrompt(SummarizeRequest{
		StartedAt: "2026-12-13T09:30:00+08:00",
		Lines: []TranscriptLine{
			{Speaker: "spk_0", StartMs: 5 * 60 * 1000, EndMs: 6 * 60 * 1000, Text: "早安"},
		},
	})
	if !strings.Contains(promptWithWallClock, "[09:35] spk_0: 早安") {
		t.Fatalf("expected wall-clock [09:35] in summarize prompt, got:\n%s", promptWithWallClock)
	}
	san := sanitizeSummarizeResult(SummarizeResult{Kind: "conversation", Summary: "聊了周末计划"})
	if san.Kind != "conversation" {
		t.Fatalf("sanitized valid kind = %q, want conversation", san.Kind)
	}
	sanInvalid := sanitizeSummarizeResult(SummarizeResult{Kind: "unknown_kind", Summary: "测试"})
	if sanInvalid.Kind != "" {
		t.Fatalf("sanitized invalid kind = %q, want empty", sanInvalid.Kind)
	}
}

func TestAPIErrorCaptureAndRetryability(t *testing.T) {
	ctx := t.Context()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"rate limit exceeded"}`, http.StatusTooManyRequests)
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
		BaseURL: srv.URL,
		APIKey:  "sk-test",
		Model:   "emb-1",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}
	_, err = emb.Embed(ctx, []string{"测试"})
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		t.Fatalf("expected *APIError, got %T (%v)", err, err)
	}
	if apiErr.StatusCode != http.StatusTooManyRequests || !apiErr.IsRetryable() {
		t.Fatalf("unexpected apiErr: %+v", apiErr)
	}
	if !strings.Contains(apiErr.Body, "rate limit exceeded") {
		t.Fatalf("expected captured error body, got %q", apiErr.Body)
	}
}

func TestASRRejectsHTTP200ErrorAndInvalidSchema(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "sample.wav", []byte("RIFFwav"))

	for _, body := range []string{
		`{"error":{"message":"not available"}}`,
		`{}`,
		`null`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))

		oai, err := NewOpenAICompatASR(OpenAICompatASRConfig{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "whisper-1"})
		if err != nil {
			srv.Close()
			t.Fatalf("NewOpenAICompatASR: %v", err)
		}
		if _, err := oai.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err == nil {
			t.Errorf("OpenAICompatASR accepted invalid HTTP 200 payload %s", body)
		}

		dg, err := NewDeepgramASR(DeepgramASRConfig{BaseURL: srv.URL, APIKey: "k", Model: "nova-3"})
		if err != nil {
			srv.Close()
			t.Fatalf("NewDeepgramASR: %v", err)
		}
		if _, err := dg.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err == nil {
			t.Errorf("DeepgramASR accepted invalid HTTP 200 payload %s", body)
		}
		srv.Close()
	}

	oaiSilent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"text":"","segments":[]}`))
	}))
	defer oaiSilent.Close()
	oai, _ := NewOpenAICompatASR(OpenAICompatASRConfig{BaseURL: oaiSilent.URL + "/v1", APIKey: "k", Model: "whisper-1"})
	if segs, err := oai.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err != nil || len(segs) != 0 {
		t.Fatalf("valid silent OpenAI response = (%v, %v), want empty nil", segs, err)
	}

	dgSilent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte(`{"metadata":{"duration":1.0},"results":{"utterances":[]}}`))
	}))
	defer dgSilent.Close()
	dg, _ := NewDeepgramASR(DeepgramASRConfig{BaseURL: dgSilent.URL, APIKey: "k", Model: "nova-3"})
	if segs, err := dg.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err != nil || len(segs) != 0 {
		t.Fatalf("valid silent Deepgram response = (%v, %v), want empty nil", segs, err)
	}
}

func TestLLMRejectsEmptySummaryAndTruncatesOversizedSingleSegment(t *testing.T) {
	ctx := t.Context()

	for _, content := range []string{"null", "{}", `{"summary":"   "}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := json.Marshal(map[string]any{
				"choices": []map[string]any{{"message": map[string]any{"content": content}}},
			})
			_, _ = w.Write(b)
		}))
		llm, _ := NewOpenAICompatLLM(OpenAICompatLLMConfig{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "gpt-4o-mini"})
		_, err := llm.Summarize(ctx, SummarizeRequest{
			Lines: []TranscriptLine{{Speaker: "spk_0", StartMs: 0, EndMs: 1000, Text: "有效内容"}},
		})
		srv.Close()
		if err == nil {
			t.Errorf("LLM accepted invalid content %q", content)
		}
	}

	var gotUserPrompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIChatRequest
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		if len(req.Messages) >= 2 {
			gotUserPrompt = req.Messages[1].Content
		}
		b, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": `{"summary":"已总结长文"}`}}},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	llm, _ := NewOpenAICompatLLM(OpenAICompatLLMConfig{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "gpt-4o-mini"})
	hugeText := "开场重点结论：" + strings.Repeat("议", 100020)
	res, err := llm.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", StartMs: 0, EndMs: 600000, Text: hugeText}},
	})
	if err != nil {
		t.Fatalf("Summarize huge single segment: %v", err)
	}
	if res.Summary != "已总结长文" {
		t.Fatalf("unexpected summary: %q", res.Summary)
	}
	if !strings.Contains(gotUserPrompt, "[00:00] spk_0: 开场重点结论：") {
		t.Fatalf("expected LLM prompt to contain real transcript prefix, got len=%d", len(gotUserPrompt))
	}
	if !strings.Contains(gotUserPrompt, "已截断") {
		t.Fatal("expected truncation marker in oversized prompt")
	}
}

func TestEmbeddingStrictFieldsAndBatchModelConsistency(t *testing.T) {
	ctx := t.Context()

	for _, payload := range []string{
		`{"model":"m","data":[{"embedding":[1,2]}]}`,
		`{"model":"m","data":[{"index":null,"embedding":[1,2]}]}`,
		`{"model":"m","data":[{"index":0,"embedding":[null,2]}]}`,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(payload))
		}))
		emb, _ := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{BaseURL: srv.URL + "/v1", APIKey: "k", Model: "m"})
		_, err := emb.Embed(ctx, []string{"测试"})
		srv.Close()
		if err == nil {
			t.Errorf("Embedding accepted invalid payload %s", payload)
		}
	}

	var batchNum atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := batchNum.Add(1)
		model := "model-A"
		if n == 2 {
			model = "model-B"
		}
		_, _ = w.Write([]byte(`{"model":"` + model + `","data":[{"index":0,"embedding":[1,2]}]}`))
	}))
	defer srv.Close()

	emb, _ := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
		BaseURL: srv.URL + "/v1", APIKey: "k", Model: "model-A", BatchSize: 1,
	})
	if _, err := emb.Embed(ctx, []string{"第一批", "第二批"}); err == nil {
		t.Fatal("expected error on conflicting embedding model across batches")
	}
}

func TestProvidersPreserveBaseURLQueryStrings(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "q.wav", []byte("RIFFwav"))

	seen := make(map[string]string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		seen[r.URL.Path] = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			_, _ = w.Write([]byte(`{"text":"你好","segments":[{"start":0,"end":1,"text":"你好"}]}`))
		case "/dg/v1/listen":
			_, _ = w.Write([]byte(`{"results":{"utterances":[{"start":0,"end":1,"transcript":"你好","speaker":0}]}}`))
		case "/openai/embeddings":
			_, _ = w.Write([]byte(`{"model":"emb","data":[{"index":0,"embedding":[0.5,0.5]}]}`))
		case "/openai/chat/completions":
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"summary\":\"摘要\"}"}}]}`))
		default:
			http.Error(w, "bad path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{BaseURL: srv.URL + "/v1?version=2", APIKey: "k", Model: "w"})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}
	if _, err := asr.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err != nil {
		t.Fatalf("OpenAICompatASR query URL: %v", err)
	}
	if seen["/v1/audio/transcriptions"] != "version=2" {
		t.Fatalf("OpenAI ASR query = %q, want version=2", seen["/v1/audio/transcriptions"])
	}

	dg, err := NewDeepgramASR(DeepgramASRConfig{BaseURL: srv.URL + "/dg?version=2", APIKey: "k", Model: "nova-3"})
	if err != nil {
		t.Fatalf("NewDeepgramASR: %v", err)
	}
	if _, err := dg.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err != nil {
		t.Fatalf("DeepgramASR query URL: %v", err)
	}
	if !strings.Contains(seen["/dg/v1/listen"], "version=2") || !strings.Contains(seen["/dg/v1/listen"], "model=nova-3") {
		t.Fatalf("Deepgram query = %q, want version=2 and model=nova-3", seen["/dg/v1/listen"])
	}

	emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{BaseURL: srv.URL + "/openai?api-version=2024-10-21", APIKey: "k", Model: "emb"})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}
	if _, err := emb.Embed(ctx, []string{"测试"}); err != nil {
		t.Fatalf("OpenAICompatEmbedding query URL: %v", err)
	}
	if seen["/openai/embeddings"] != "api-version=2024-10-21" {
		t.Fatalf("Embedding query = %q", seen["/openai/embeddings"])
	}

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{BaseURL: srv.URL + "/openai?api-version=2024-10-21", APIKey: "k", Model: "gpt"})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}
	if _, err := llm.Summarize(ctx, SummarizeRequest{Lines: []TranscriptLine{{Speaker: "spk_0", Text: "你好"}}}); err != nil {
		t.Fatalf("OpenAICompatLLM query URL: %v", err)
	}
	if seen["/openai/chat/completions"] != "api-version=2024-10-21" {
		t.Fatalf("LLM query = %q", seen["/openai/chat/completions"])
	}
}

func TestFormatOpenAIHotwordPrompt(t *testing.T) {
	if got := FormatOpenAIHotwordPrompt("", nil); got != "" {
		t.Fatalf("empty base + nil hotwords = %q, want empty", got)
	}
	if got := FormatOpenAIHotwordPrompt("   ", []string{"", "  "}); got != "" {
		t.Fatalf("whitespace base + blank hotwords = %q, want empty", got)
	}
	if got := FormatOpenAIHotwordPrompt("产品架构评审", nil); got != "产品架构评审" {
		t.Fatalf("base only = %q, want 产品架构评审", got)
	}
	if got := FormatOpenAIHotwordPrompt("", []string{" TiDB ", "OceanBase", "TiDB", "飞书文档"}); got != "TiDB, OceanBase, 飞书文档" {
		t.Fatalf("hotwords only = %q", got)
	}
	if got := FormatOpenAIHotwordPrompt("数据库架构", []string{"TiDB", "OceanBase"}); got != "数据库架构, TiDB, OceanBase" {
		t.Fatalf("base + hotwords = %q", got)
	}

	many := make([]string, 200)
	for i := range many {
		many[i] = fmt.Sprintf("专有名词%03d", i)
	}
	capped := FormatOpenAIHotwordPrompt("背景提示", many)
	if !strings.HasPrefix(capped, "背景提示, 专有名词000") {
		t.Fatalf("capped prompt did not preserve basePrompt: %q", capped)
	}
	if rc := utf8.RuneCountInString(capped); rc > maxOpenAIHotwordPromptRunes {
		t.Fatalf("capped prompt runes = %d, want <= %d", rc, maxOpenAIHotwordPromptRunes)
	}
	if strings.HasSuffix(capped, ",") || strings.HasSuffix(capped, ", ") {
		t.Fatalf("capped prompt ended with dangling separator: %q", capped)
	}
}

func TestOpenAICompatASRHotwordsAndEmptyZeroChange(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "hotwords.wav", []byte("RIFFwav"))

	var (
		hasPrompt bool
		gotPrompt string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		vals, ok := r.MultipartForm.Value["prompt"]
		hasPrompt = ok
		if len(vals) > 0 {
			gotPrompt = vals[0]
		} else {
			gotPrompt = ""
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok","segments":[{"start":0,"end":1,"text":"ok"}]}`))
	}))
	defer srv.Close()

	asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-hw",
		Model:   "whisper-1",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	if _, err := asr.Transcribe(ctx, ASRRequest{AudioPath: audioPath}); err != nil {
		t.Fatalf("Transcribe empty hotwords: %v", err)
	}
	if hasPrompt {
		t.Fatalf("expected prompt field omitted when both Prompt and Hotwords are empty, got %q", gotPrompt)
	}

	if _, err := asr.Transcribe(ctx, ASRRequest{
		AudioPath: audioPath,
		Hotwords:  []string{"TiDB", "OceanBase", "飞书文档"},
	}); err != nil {
		t.Fatalf("Transcribe with hotwords: %v", err)
	}
	if !hasPrompt || gotPrompt != "TiDB, OceanBase, 飞书文档" {
		t.Fatalf("prompt = (%v, %q), want (true, %q)", hasPrompt, gotPrompt, "TiDB, OceanBase, 飞书文档")
	}

	if _, err := asr.Transcribe(ctx, ASRRequest{
		AudioPath: audioPath,
		Prompt:    "数据库周会",
		Hotwords:  []string{"TiDB", "OceanBase"},
	}); err != nil {
		t.Fatalf("Transcribe with prompt + hotwords: %v", err)
	}
	if !hasPrompt || gotPrompt != "数据库周会, TiDB, OceanBase" {
		t.Fatalf("prompt with base = (%v, %q), want (true, %q)", hasPrompt, gotPrompt, "数据库周会, TiDB, OceanBase")
	}
}

func TestDeepgramASRKeytermsAndEmptyZeroChange(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "dg-hw.wav", []byte("RIFFwav"))

	var (
		gotRawQuery string
		gotQuery    url.Values
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gotRawQuery = r.URL.RawQuery
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"duration":1.0},"results":{"utterances":[{"start":0,"end":1,"transcript":"ok","speaker":0}]}}`))
	}))
	defer srv.Close()

	dg, err := NewDeepgramASR(DeepgramASRConfig{
		BaseURL:  srv.URL,
		APIKey:   "dg-hw",
		Model:    "nova-3",
		Language: "zh",
	})
	if err != nil {
		t.Fatalf("NewDeepgramASR: %v", err)
	}

	if _, err := dg.Transcribe(ctx, ASRRequest{AudioPath: audioPath, Diarize: true}); err != nil {
		t.Fatalf("Transcribe empty hotwords: %v", err)
	}
	wantBaseline := "diarize=true&language=zh&model=nova-3&smart_format=true&utterances=true"
	if gotRawQuery != wantBaseline {
		t.Fatalf("empty hotwords query = %q, want byte-identical %q", gotRawQuery, wantBaseline)
	}

	if _, err := dg.Transcribe(ctx, ASRRequest{
		AudioPath: audioPath,
		Diarize:   true,
		Hotwords:  []string{" TiDB ", "", "OceanBase", "TiDB", "飞书文档"},
	}); err != nil {
		t.Fatalf("Transcribe with hotwords: %v", err)
	}
	wantKeyterms := []string{"TiDB", "OceanBase", "飞书文档"}
	if !slices.Equal(gotQuery["keyterm"], wantKeyterms) {
		t.Fatalf("keyterms = %v, want %v", gotQuery["keyterm"], wantKeyterms)
	}

	many := make([]string, 130)
	for i := range many {
		many[i] = fmt.Sprintf("Term%03d", i)
	}
	if _, err := dg.Transcribe(ctx, ASRRequest{
		AudioPath: audioPath,
		Diarize:   false,
		Hotwords:  many,
	}); err != nil {
		t.Fatalf("Transcribe with >100 hotwords: %v", err)
	}
	if len(gotQuery["keyterm"]) != maxDeepgramHotwordTerms {
		t.Fatalf("len(keyterm) = %d, want cap %d", len(gotQuery["keyterm"]), maxDeepgramHotwordTerms)
	}
	if gotQuery["keyterm"][0] != "Term000" || gotQuery["keyterm"][99] != "Term099" {
		t.Fatalf("unexpected capped keyterm bounds: first=%q last=%q", gotQuery["keyterm"][0], gotQuery["keyterm"][99])
	}
}

func TestOpenAIModelPromptGuardAndWhisperTokenBudget(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "model-prompt.wav", []byte("RIFFwav"))

	var (
		hasPrompt bool
		gotPrompt string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		vals, ok := r.MultipartForm.Value["prompt"]
		hasPrompt = ok
		if len(vals) > 0 {
			gotPrompt = vals[0]
		} else {
			gotPrompt = ""
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"text":"ok","segments":[{"start":0,"end":1,"text":"ok"}]}`))
	}))
	defer srv.Close()

	for _, diarizeModel := range []string{
		"gpt-4o-transcribe-diarize",
		"GPT-4O-TRANSCRIBE-DIARIZE",
		"gpt-4o-transcribe-diarize-2025-10-15",
	} {
		asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
			BaseURL: srv.URL + "/v1", APIKey: "k", Model: diarizeModel,
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatASR(%s): %v", diarizeModel, err)
		}
		if _, err := asr.Transcribe(ctx, ASRRequest{
			AudioPath: audioPath,
			Diarize:   true,
			Prompt:    "会议背景",
			Hotwords:  []string{"OceanBase", "TiDB"},
		}); err != nil {
			t.Fatalf("Transcribe(%s): %v", diarizeModel, err)
		}
		if hasPrompt {
			t.Fatalf("model %s must omit prompt, got %q", diarizeModel, gotPrompt)
		}
	}

	for _, tc := range []struct {
		model   string
		diarize bool
	}{
		{"whisper-1", true},
		{"whisper-1", false},
		{"gpt-4o-transcribe", true},
		{"gpt-4o-mini-transcribe", false},
	} {
		asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
			BaseURL: srv.URL + "/v1", APIKey: "k", Model: tc.model,
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatASR(%s): %v", tc.model, err)
		}
		if _, err := asr.Transcribe(ctx, ASRRequest{
			AudioPath: audioPath,
			Diarize:   tc.diarize,
			Hotwords:  []string{"OceanBase", "TiDB"},
		}); err != nil {
			t.Fatalf("Transcribe(%s, diarize=%v): %v", tc.model, tc.diarize, err)
		}
		if !hasPrompt || gotPrompt != "OceanBase, TiDB" {
			t.Fatalf("model %s diarize=%v: prompt=(%v, %q), want (true, %q)", tc.model, tc.diarize, hasPrompt, gotPrompt, "OceanBase, TiDB")
		}
	}

	cjk240 := make([]string, 240)
	for i := range cjk240 {
		cjk240[i] = fmt.Sprintf("专有名词%03d", i)
	}
	whisperASR, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: srv.URL + "/v1", APIKey: "k", Model: "whisper-1",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR whisper-1: %v", err)
	}
	if _, err := whisperASR.Transcribe(ctx, ASRRequest{
		AudioPath: audioPath,
		Prompt:    "架构评审",
		Hotwords:  cjk240,
	}); err != nil {
		t.Fatalf("Transcribe whisper-1 240 CJK: %v", err)
	}
	if !hasPrompt || !strings.HasPrefix(gotPrompt, "架构评审, 专有名词000") {
		t.Fatalf("whisper-1 240 CJK prompt lost basePrompt or early priority term: %q", gotPrompt)
	}
	if est := estimateWhisperTokens(gotPrompt); est > maxWhisperPromptTokens {
		t.Fatalf("whisper-1 prompt estimated tokens = %d, want <= %d (prompt=%q)", est, maxWhisperPromptTokens, gotPrompt)
	}
	if strings.Contains(gotPrompt, "专有名词239") {
		t.Fatalf("whisper-1 prompt should have stopped before 240th CJK term: %q", gotPrompt)
	}

	gptPrompt := FormatOpenAIHotwordPromptForModel("gpt-4o-transcribe", "架构评审", cjk240)
	if utf8.RuneCountInString(gptPrompt) <= utf8.RuneCountInString(gotPrompt) {
		t.Fatalf("expected non-Whisper gpt-4o-transcribe to allow larger 800-rune prompt than whisper-1 (%d <= %d)",
			utf8.RuneCountInString(gptPrompt), utf8.RuneCountInString(gotPrompt))
	}
	if rc := utf8.RuneCountInString(gptPrompt); rc > maxOpenAIHotwordPromptRunes {
		t.Fatalf("gpt-4o-transcribe prompt runes = %d, want <= %d", rc, maxOpenAIHotwordPromptRunes)
	}
}

func TestDeepgramModelRoutingTokenBudgetAndBaseURLPreservation(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "dg-routing.wav", []byte("RIFFwav"))

	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"metadata":{"duration":1.0},"results":{"utterances":[{"start":0,"end":1,"transcript":"ok","speaker":0}]}}`))
	}))
	defer srv.Close()

	longCJK := make([]string, 60)
	for i := range longCJK {
		longCJK[i] = fmt.Sprintf("超级无敌长的专有名词测试词条%02d", i)
	}
	dgNova3, err := NewDeepgramASR(DeepgramASRConfig{
		BaseURL: srv.URL + "?version=2&keyterm=ExistingTerm",
		APIKey:  "k",
		Model:   "nova-3-general",
	})
	if err != nil {
		t.Fatalf("NewDeepgramASR nova-3: %v", err)
	}
	if _, err := dgNova3.Transcribe(ctx, ASRRequest{
		AudioPath: audioPath,
		Hotwords:  append([]string{"ExistingTerm"}, longCJK...),
	}); err != nil {
		t.Fatalf("Transcribe nova-3: %v", err)
	}
	if gotQuery.Get("version") != "2" {
		t.Fatalf("expected BaseURL version=2 preserved, got %v", gotQuery)
	}
	if len(gotQuery["keywords"]) != 0 {
		t.Fatalf("nova-3 should not send keywords, got %v", gotQuery["keywords"])
	}
	keyterms := gotQuery["keyterm"]
	if len(keyterms) == 0 || keyterms[0] != "ExistingTerm" {
		t.Fatalf("expected ExistingTerm preserved first without duplicate, got %v", keyterms)
	}
	if slices.Contains(keyterms[1:], "ExistingTerm") {
		t.Fatalf("ExistingTerm was duplicated in keyterms: %v", keyterms)
	}
	totalTokens := 0
	for _, kt := range keyterms {
		totalTokens += estimateDeepgramKeytermTokens(kt)
	}
	if totalTokens > maxDeepgramKeytermTokens {
		t.Fatalf("nova-3 keyterm estimated tokens = %d, want <= %d (count=%d)", totalTokens, maxDeepgramKeytermTokens, len(keyterms))
	}
	if len(keyterms) >= len(longCJK) {
		t.Fatalf("expected token budget to cap long CJK keyterms below %d, got %d", len(longCJK), len(keyterms))
	}

	dgNova2, err := NewDeepgramASR(DeepgramASRConfig{
		BaseURL: srv.URL + "?version=2",
		APIKey:  "k",
		Model:   "nova-2-meeting",
	})
	if err != nil {
		t.Fatalf("NewDeepgramASR nova-2: %v", err)
	}
	manyASCII := make([]string, 120)
	for i := range manyASCII {
		manyASCII[i] = fmt.Sprintf("Word%03d", i)
	}
	if _, err := dgNova2.Transcribe(ctx, ASRRequest{AudioPath: audioPath, Hotwords: manyASCII}); err != nil {
		t.Fatalf("Transcribe nova-2: %v", err)
	}
	if len(gotQuery["keyterm"]) != 0 {
		t.Fatalf("nova-2 should not send keyterm, got %v", gotQuery["keyterm"])
	}
	if len(gotQuery["keywords"]) != maxDeepgramHotwordTerms {
		t.Fatalf("nova-2 keywords count = %d, want %d", len(gotQuery["keywords"]), maxDeepgramHotwordTerms)
	}
	if gotQuery.Get("version") != "2" {
		t.Fatalf("nova-2 lost BaseURL query param version=2: %v", gotQuery)
	}

	for _, unknownModel := range []string{"custom-asr-v1", "nova-4", "whisper-large"} {
		dgUnknown, err := NewDeepgramASR(DeepgramASRConfig{
			BaseURL: srv.URL + "?version=2",
			APIKey:  "k",
			Model:   unknownModel,
		})
		if err != nil {
			t.Fatalf("NewDeepgramASR(%s): %v", unknownModel, err)
		}
		if _, err := dgUnknown.Transcribe(ctx, ASRRequest{
			AudioPath: audioPath,
			Hotwords:  []string{"OceanBase", "TiDB"},
		}); err != nil {
			t.Fatalf("Transcribe(%s): %v", unknownModel, err)
		}
		if len(gotQuery["keyterm"]) != 0 || len(gotQuery["keywords"]) != 0 {
			t.Fatalf("unknown model %s should omit hotword query params, got %v", unknownModel, gotQuery)
		}
		if gotQuery.Get("version") != "2" {
			t.Fatalf("unknown model %s lost BaseURL param: %v", unknownModel, gotQuery)
		}
	}
}

func TestDeepgramTransportErrorRedactsHotwordsQuery(t *testing.T) {
	audioPath := writeTempAudioFile(t, "dg-err.wav", []byte("RIFFwav"))
	secretASCII := "TopSecretProjectXYZ"
	secretCJK := "绝密代号凤凰"
	secretCJKEncoded := url.QueryEscape(secretCJK)

	t.Run("canceled_context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		dg, err := NewDeepgramASR(DeepgramASRConfig{
			BaseURL: "http://127.0.0.1:1",
			APIKey:  "k",
			Model:   "nova-3",
		})
		if err != nil {
			t.Fatalf("NewDeepgramASR: %v", err)
		}
		_, err = dg.Transcribe(ctx, ASRRequest{
			AudioPath: audioPath,
			Hotwords:  []string{secretASCII, secretCJK},
		})
		if err == nil {
			t.Fatal("expected error for canceled context")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected errors.Is(err, context.Canceled), got %v", err)
		}
		msg := err.Error()
		for _, leaked := range []string{secretASCII, secretCJK, secretCJKEncoded, "keyterm="} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("transport error leaked %q in %q", leaked, msg)
			}
		}
	})

	t.Run("timeout_preserves_url_error_timeout", func(t *testing.T) {
		block := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-block:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(block)
			srv.Close()
		}()

		dg, err := NewDeepgramASR(DeepgramASRConfig{
			BaseURL:    srv.URL,
			APIKey:     "k",
			Model:      "nova-3",
			HTTPClient: &http.Client{Timeout: 40 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("NewDeepgramASR: %v", err)
		}
		_, err = dg.Transcribe(t.Context(), ASRRequest{
			AudioPath: audioPath,
			Hotwords:  []string{secretASCII, secretCJK},
		})
		if err == nil {
			t.Fatal("expected timeout error")
		}
		urlErr, ok := errors.AsType[*url.Error](err)
		if !ok || !urlErr.Timeout() {
			t.Fatalf("expected *url.Error with Timeout()=true, got %T (%v)", err, err)
		}
		msg := err.Error()
		for _, leaked := range []string{secretASCII, secretCJK, secretCJKEncoded, "keyterm="} {
			if strings.Contains(msg, leaked) {
				t.Fatalf("timeout error leaked %q in %q", leaked, msg)
			}
		}
	})
}

func TestOpenAICompatLLMCorrectTranscript(t *testing.T) {
	ctx := t.Context()

	var (
		gotReq   openAIChatRequest
		respBody string
		status   = http.StatusOK
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotReq)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-correct",
		Model:   "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	var _ TranscriptCorrector = llm

	emptyRes, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{})
	if err != nil || len(emptyRes.Edits) != 0 {
		t.Fatalf("empty window = (%+v, %v), want empty nil", emptyRes, err)
	}

	content := "```json\n" + `{"edits":[{"seq":3,"from":"飞数妙计","to":"飞书妙记"},{"seq":4,"from":"太瑞","to":"Tauri"}]}` + "\n```"
	b, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": content}}},
	})
	respBody = string(b)

	res, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
		SessionTitle: "桌面端架构评审",
		SourceType:   "desktop_macos",
		SourceApp:    "feishu",
		Tags:         []string{"架构", "桌面端"},
		Speakers:     []string{"[我]", "spk_0"},
		Hotwords:     []string{"飞书妙记", "Tauri"},
		SessionGlossary: []GlossaryEntry{
			{From: "思快莱特", To: "SQLite"},
		},
		ContextBefore: []CorrectionLine{{Seq: 2, Speaker: "[我]", Text: "下面对齐桌面端工具链。"}},
		Window: []CorrectionLine{
			{Seq: 3, Speaker: "spk_0", Text: "我们参考了飞数妙计的导出体验。"},
			{Seq: 4, Speaker: "[我]", Text: "前端壳子这次确定用太瑞。"},
		},
		ContextAfter: []CorrectionLine{{Seq: 5, Speaker: "spk_0", Text: "好，那就这么定了。"}},
	})
	if err != nil {
		t.Fatalf("CorrectTranscript: %v", err)
	}
	if gotReq.ResponseFormat.Type != "json_object" || gotReq.Temperature == nil || *gotReq.Temperature != 0 {
		t.Fatalf("unexpected chat request options: %+v", gotReq)
	}
	if len(gotReq.Messages) != 2 {
		t.Fatalf("unexpected message count: %+v", gotReq.Messages)
	}
	sysPrompt := gotReq.Messages[0].Content
	if !strings.Contains(sysPrompt, "2~6 字") {
		t.Fatalf("system prompt missing 2~6 char phrase guidance:\n%s", sysPrompt)
	}
	userPrompt := gotReq.Messages[1].Content
	wantOrder := []string{
		"记录元信息：",
		"- 标题: 桌面端架构评审",
		"- 来源类型: desktop_macos",
		"- 应用: feishu",
		"- 说话人标签: [我], spk_0",
		"- 标签: 架构, 桌面端",
		"个人热词词表（优先参考拼写）：",
		"- 飞书妙记",
		"本场前序已确认术语（保持全场拼写一致）：",
		"- 思快莱特 -> SQLite",
		"前文上下文（仅供理解，禁止修改）：",
		"[seq=2] [我]: 下面对齐桌面端工具链。",
		"待校正窗口（仅可针对以下 seq 输出 edits）：",
		"[seq=3] spk_0: 我们参考了飞数妙计的导出体验。",
		"后文上下文（仅供理解，禁止修改）：",
		"[seq=5] spk_0: 好，那就这么定了。",
	}
	lastIdx := -1
	for _, needle := range wantOrder {
		idx := strings.Index(userPrompt, needle)
		if idx < 0 {
			t.Fatalf("correction prompt missing %q:\n%s", needle, userPrompt)
		}
		if idx <= lastIdx {
			t.Fatalf("correction prompt section %q appeared out of order (idx=%d <= prev=%d):\n%s", needle, idx, lastIdx, userPrompt)
		}
		lastIdx = idx
	}
	if len(res.Edits) != 2 || res.Edits[0] != (CorrectionEdit{Seq: 3, From: "飞数妙计", To: "飞书妙记"}) || res.Edits[1] != (CorrectionEdit{Seq: 4, From: "太瑞", To: "Tauri"}) {
		t.Fatalf("unexpected edits: %+v", res.Edits)
	}

	bEmpty, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": `{"edits":[]}`}}},
	})
	respBody = string(bEmpty)
	noEdits, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Window: []CorrectionLine{{Seq: 1, Speaker: "[我]", Text: "这句话没有错别字。"}},
	})
	if err != nil || len(noEdits.Edits) != 0 {
		t.Fatalf("no-op edits = (%+v, %v), want empty nil", noEdits, err)
	}

	bMissing, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": `{"summary":"wrong schema"}`}}},
	})
	respBody = string(bMissing)
	if _, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Window: []CorrectionLine{{Seq: 1, Speaker: "[我]", Text: "测试"}},
	}); err == nil {
		t.Fatal("expected error when edits array is missing")
	}
}

func TestOpenAICompatLLMCorrectTranscriptRejectsMissingNullBlankFields(t *testing.T) {
	ctx := t.Context()

	content := `{
		"edits": [
			{"seq": 0, "from": "不"},
			{"seq": 0, "from": "不", "to": null},
			{"seq": 0, "from": "不", "to": "   "},
			{"from": "不", "to": "已"},
			{"seq": null, "from": "不", "to": "已"},
			{"seq": -1, "from": "不", "to": "已"},
			{"seq": 0, "to": "同意"},
			{"seq": 0, "from": "  ", "to": "同意"},
			{"seq": 1, "from": "飞数妙计", "to": "飞书妙记"}
		]
	}`
	respBytes, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"message": map[string]any{"content": content}}},
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-test",
		Model:   "gpt-4o-mini",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	res, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Window: []CorrectionLine{
			{Seq: 0, Speaker: "[我]", Text: "不同意"},
			{Seq: 1, Speaker: "spk_0", Text: "我们接入飞数妙计。"},
		},
	})
	if err != nil {
		t.Fatalf("CorrectTranscript: %v", err)
	}
	if len(res.Edits) != 1 || res.Edits[0] != (CorrectionEdit{Seq: 1, From: "飞数妙计", To: "飞书妙记"}) {
		t.Fatalf("expected only valid seq=1 edit, got %+v", res.Edits)
	}

	for _, badURL := range []string{
		"https://:443/v1",
		"http://127.0.0.1:99999/v1",
		"http://127.0.0.1:0/v1",
		"https://example.test:/v1",
	} {
		if _, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL: badURL, APIKey: "k", Model: "m",
		}); err == nil {
			t.Fatalf("NewOpenAICompatLLM accepted invalid URL %q", badURL)
		}
	}
}

func TestDeepgramContentTypeForAudioIncludesWebM(t *testing.T) {
	cases := map[string]string{
		"clip.ogg":  "audio/ogg",
		"clip.opus": "audio/ogg",
		"clip.webm": "audio/webm",
		"clip.WEBM": "audio/webm",
		"clip.wav":  "audio/wav",
		"clip.m4a":  "audio/mp4",
		"clip.mp3":  "audio/mpeg",
		"clip.flac": "audio/flac",
		"clip.bin":  "application/octet-stream",
	}
	for path, want := range cases {
		if got := contentTypeForAudio(path); got != want {
			t.Errorf("contentTypeForAudio(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestOpenAICompatLLMReasoningModelsAndParamSerialization(t *testing.T) {
	ctx := t.Context()

	var lastPayload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastPayload = nil
		if err := json.Unmarshal(raw, &lastPayload); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var content string
		if strings.Contains(string(raw), "待校正窗口") {
			content = `{"edits":[]}`
		} else {
			content = `{"summary":"推理模型摘要成功"}`
		}
		b, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	// 1. Known OpenAI reasoning models omit temperature automatically for both Summarize and CorrectTranscript.
	for _, model := range []string{
		"gpt-6.1-terra",
		"gpt-6.3-astra",
		"gpt-6.2-astra",
		"gpt-6-luna",
		"gpt-5.6-luna",
		"gpt-5.5",
		"gpt-5",
		"gpt-5-mini",
		"o1",
		"o1-mini",
		"o3",
		"o3-mini",
		"o4-mini",
		"openai/gpt-6.1-terra",
	} {
		llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL: srv.URL + "/v1",
			APIKey:  "sk-test",
			Model:   model,
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatLLM(%s): %v", model, err)
		}
		if _, err := llm.Summarize(ctx, SummarizeRequest{
			Lines: []TranscriptLine{{Speaker: "spk_0", Text: "讨论推理模型兼容性。"}},
		}); err != nil {
			t.Fatalf("Summarize(%s): %v", model, err)
		}
		for _, omitted := range []string{"temperature", "reasoning_effort", "top_p", "max_completion_tokens", "max_tokens", "seed"} {
			if _, exists := lastPayload[omitted]; exists {
				t.Fatalf("Summarize(%s) must omit %q by default, payload=%v", model, omitted, lastPayload)
			}
		}

		if _, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
			Window: []CorrectionLine{{Seq: 0, Speaker: "spk_0", Text: "讨论推理模型兼容性。"}},
		}); err != nil {
			t.Fatalf("CorrectTranscript(%s): %v", model, err)
		}
		if _, exists := lastPayload["temperature"]; exists {
			t.Fatalf("CorrectTranscript(%s) must omit temperature by default, payload=%v", model, lastPayload)
		}
	}

	// 2. Non-reasoning models retain default temperatures (0.2 for Summarize, 0 for CorrectTranscript) and omit optional params.
	for _, model := range []string{"gpt-4o-mini", "gpt-4.1", "deepseek-chat", "qwen-plus"} {
		llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL: srv.URL + "/v1",
			APIKey:  "sk-test",
			Model:   model,
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatLLM(%s): %v", model, err)
		}
		if _, err := llm.Summarize(ctx, SummarizeRequest{
			Lines: []TranscriptLine{{Speaker: "spk_0", Text: "普通模型摘要。"}},
		}); err != nil {
			t.Fatalf("Summarize(%s): %v", model, err)
		}
		if gotTemp, ok := lastPayload["temperature"].(float64); !ok || gotTemp != 0.2 {
			t.Fatalf("Summarize(%s) temperature = %#v, want 0.2", model, lastPayload["temperature"])
		}
		for _, omitted := range []string{"reasoning_effort", "top_p", "max_completion_tokens", "max_tokens", "seed"} {
			if _, exists := lastPayload[omitted]; exists {
				t.Fatalf("Summarize(%s) should omit %q, payload=%v", model, omitted, lastPayload)
			}
		}

		if _, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
			Window: []CorrectionLine{{Seq: 0, Speaker: "spk_0", Text: "普通模型校对。"}},
		}); err != nil {
			t.Fatalf("CorrectTranscript(%s): %v", model, err)
		}
		if gotTemp, ok := lastPayload["temperature"].(float64); !ok || gotTemp != 0 {
			t.Fatalf("CorrectTranscript(%s) temperature = %#v, want 0", model, lastPayload["temperature"])
		}
	}

	// 3. Reasoning model with explicit reasoning_effort=medium + max_completion_tokens + seed=0.
	llmReason, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL:             srv.URL + "/v1",
		APIKey:              "sk-test",
		Model:               "gpt-6.1-terra",
		ReasoningEffort:     "MEDIUM",
		MaxCompletionTokens: 8192,
		Seed:                new(0),
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM reasoning: %v", err)
	}
	if _, err := llmReason.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "测试推理参数。"}},
	}); err != nil {
		t.Fatalf("Summarize reasoning: %v", err)
	}
	if lastPayload["reasoning_effort"] != "medium" {
		t.Fatalf("reasoning_effort = %#v, want medium", lastPayload["reasoning_effort"])
	}
	if lastPayload["max_completion_tokens"] != float64(8192) {
		t.Fatalf("max_completion_tokens = %#v, want 8192", lastPayload["max_completion_tokens"])
	}
	if gotSeed, ok := lastPayload["seed"].(float64); !ok || gotSeed != 0 {
		t.Fatalf("seed = %#v, want explicit 0", lastPayload["seed"])
	}
	for _, omitted := range []string{"temperature", "top_p", "max_tokens"} {
		if _, exists := lastPayload[omitted]; exists {
			t.Fatalf("expected %q omitted, payload=%v", omitted, lastPayload)
		}
	}

	// 4. Reasoning model with reasoning_effort=none allows default and explicit temperature/top_p.
	llmNoReason, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL:         srv.URL + "/v1",
		APIKey:          "sk-test",
		Model:           "gpt-6.1-terra",
		ReasoningEffort: "none",
		TopP:            new(0.9),
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM reasoning_effort=none: %v", err)
	}
	if _, err := llmNoReason.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "关闭思考模式。"}},
	}); err != nil {
		t.Fatalf("Summarize reasoning_effort=none: %v", err)
	}
	if lastPayload["reasoning_effort"] != "none" || lastPayload["temperature"] != 0.2 || lastPayload["top_p"] != 0.9 {
		t.Fatalf("unexpected payload for reasoning_effort=none: %v", lastPayload)
	}

	// 5. Explicit OmitTemperature suppresses temperature even on non-reasoning models; non-none reasoning_effort suppresses default temperature on any model name.
	llmOmit, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL:         srv.URL + "/v1",
		APIKey:          "sk-test",
		Model:           "gpt-4o-mini",
		OmitTemperature: true,
		MaxTokens:       2048,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM omit temp: %v", err)
	}
	if _, err := llmOmit.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "显式省略温度。"}},
	}); err != nil {
		t.Fatalf("Summarize omit temp: %v", err)
	}
	if _, exists := lastPayload["temperature"]; exists {
		t.Fatalf("OmitTemperature must omit temperature, payload=%v", lastPayload)
	}
	if lastPayload["max_tokens"] != float64(2048) {
		t.Fatalf("max_tokens = %#v, want 2048", lastPayload["max_tokens"])
	}
	if _, exists := lastPayload["max_completion_tokens"]; exists {
		t.Fatalf("max_completion_tokens should be omitted when only MaxTokens is set, payload=%v", lastPayload)
	}

	llmEffortOnAlias, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL:         srv.URL + "/v1",
		APIKey:          "sk-test",
		Model:           "my-custom-alias",
		ReasoningEffort: "low",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM alias with effort: %v", err)
	}
	if _, err := llmEffortOnAlias.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Window: []CorrectionLine{{Seq: 0, Speaker: "spk_0", Text: "测试别名推理强度。"}},
	}); err != nil {
		t.Fatalf("CorrectTranscript alias with effort: %v", err)
	}
	if _, exists := lastPayload["temperature"]; exists {
		t.Fatalf("non-none reasoning_effort must omit default temperature, payload=%v", lastPayload)
	}
	if lastPayload["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort = %#v, want low", lastPayload["reasoning_effort"])
	}

	// 6. Explicit zero values for temperature=0, top_p=0, seed=0 must be serialized (not dropped by omitzero).
	llmZeros, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL:     srv.URL + "/v1",
		APIKey:      "sk-test",
		Model:       "gpt-4o-mini",
		Temperature: new(0.0),
		TopP:        new(0.0),
		Seed:        new(0),
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM explicit zeros: %v", err)
	}
	if _, err := llmZeros.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "显式零值序列化。"}},
	}); err != nil {
		t.Fatalf("Summarize explicit zeros: %v", err)
	}
	for _, key := range []string{"temperature", "top_p", "seed"} {
		val, exists := lastPayload[key]
		if !exists || val != float64(0) {
			t.Fatalf("expected explicit 0 for %q, got exists=%v val=%#v", key, exists, val)
		}
	}
}

func TestOpenAICompatLLMUnsupportedTemperatureFallbackAndLatch(t *testing.T) {
	ctx := t.Context()

	var (
		calls         atomic.Int32
		rejectMessage = `{"error":{"message":"Unsupported value: 'temperature' does not support 0 with this model. Only the default (1) value is supported.","type":"invalid_request_error","param":"temperature","code":"unsupported_value"}}`
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		w.Header().Set("Content-Type", "application/json")
		if _, hasTemp := body["temperature"]; hasTemp {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(rejectMessage))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"summary\":\"降级重试成功\"}"}}]}`))
	}))
	defer srv.Close()

	// 1. Unrecognized deployment alias with auto temperature hits 400 once, retries without temperature, and latches.
	aliasLLM, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-test",
		Model:   "my-azure-reasoning-deployment",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM alias: %v", err)
	}
	res1, err := aliasLLM.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "第一次调用触发自动降级。"}},
	})
	if err != nil {
		t.Fatalf("first Summarize with fallback failed: %v", err)
	}
	if res1.Summary != "降级重试成功" || calls.Load() != 2 {
		t.Fatalf("first Summarize = (%q, calls=%d), want (降级重试成功, 2)", res1.Summary, calls.Load())
	}

	// Second call skips temperature immediately -> only 1 HTTP call (total 3).
	res2, err := aliasLLM.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "第二次调用已记忆省略温度。"}},
	})
	if err != nil {
		t.Fatalf("second Summarize after latch failed: %v", err)
	}
	if res2.Summary != "降级重试成功" || calls.Load() != 3 {
		t.Fatalf("second Summarize = (%q, calls=%d), want (降级重试成功, 3)", res2.Summary, calls.Load())
	}

	// 2. Explicit user-configured temperature must NOT be silently stripped on 400.
	calls.Store(0)
	explicitLLM, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL:     srv.URL + "/v1",
		APIKey:      "sk-test",
		Model:       "my-azure-reasoning-deployment",
		Temperature: new(0.2),
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM explicit temp: %v", err)
	}
	_, err = explicitLLM.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "用户显式温度报错不应静默吞掉。"}},
	})
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode != http.StatusBadRequest || calls.Load() != 1 {
		t.Fatalf("explicit temperature 400 = (err=%v, calls=%d), want single 400 *APIError", err, calls.Load())
	}

	// 3. Unrelated 400 error must NOT trigger retry even when temperature was auto-selected.
	calls.Store(0)
	rejectMessage = `{"error":{"message":"Model not found","type":"invalid_request_error","param":"model","code":"model_not_found"}}`
	otherErrLLM, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-test",
		Model:   "non-existent-model",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM unrelated 400: %v", err)
	}
	_, err = otherErrLLM.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "无关错误不重试。"}},
	})
	if err == nil || calls.Load() != 1 {
		t.Fatalf("unrelated 400 = (err=%v, calls=%d), want single error call", err, calls.Load())
	}
}

func TestOpenAICompatLLMConfigValidationAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  OpenAICompatLLMConfig
	}{
		{
			name: "invalid reasoning_effort",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", ReasoningEffort: "turbo"},
		},
		{
			name: "both Temperature and OmitTemperature",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", Temperature: new(0.5), OmitTemperature: true},
		},
		{
			name: "temperature below 0",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", Temperature: new(-0.1)},
		},
		{
			name: "temperature above 2",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", Temperature: new(2.1)},
		},
		{
			name: "top_p below 0",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", TopP: new(-0.1)},
		},
		{
			name: "top_p above 1",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", TopP: new(1.1)},
		},
		{
			name: "negative max_completion_tokens",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", MaxCompletionTokens: -1},
		},
		{
			name: "negative max_tokens",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", MaxTokens: -1},
		},
		{
			name: "both max_completion_tokens and max_tokens",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", MaxCompletionTokens: 1024, MaxTokens: 512},
		},
		{
			name: "negative timeout",
			cfg:  OpenAICompatLLMConfig{BaseURL: "https://api.example.com/v1", APIKey: "k", Model: "m", Timeout: -time.Second},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewOpenAICompatLLM(tc.cfg); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	block := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-block:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(block)
		srv.Close()
	}()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "k",
		Model:   "gpt-6.1-terra",
		Timeout: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM timeout: %v", err)
	}
	_, err = llm.Summarize(t.Context(), SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "spk_0", Text: "超时测试"}},
	})
	if err == nil {
		t.Fatal("expected timeout error from custom LLM Timeout")
	}
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok || !urlErr.Timeout() {
		t.Fatalf("expected *url.Error Timeout()=true, got %T (%v)", err, err)
	}
}

func TestASRSegmentWordsJSONSerialization(t *testing.T) {
	segWithWords := ASRSegment{
		StartMs:    1000,
		EndMs:      4200,
		Speaker:    "spk_0",
		Text:       "hello world",
		Confidence: 0.95,
		Words: []ASRWord{
			{Text: "hello", StartMs: 1120, EndMs: 1800, Speaker: "spk_0", Confidence: 0.97},
			{Text: "world", StartMs: 1900, EndMs: 3950},
		},
	}

	raw, err := json.Marshal(segWithWords)
	if err != nil {
		t.Fatalf("json.Marshal(segWithWords): %v", err)
	}
	jsonStr := string(raw)
	for _, want := range []string{`"words":[`, `"text":"hello"`, `"start_ms":1120`, `"end_ms":1800`, `"speaker":"spk_0"`, `"confidence":0.97`} {
		if !strings.Contains(jsonStr, want) {
			t.Fatalf("marshaled ASRSegment %s missing %s", jsonStr, want)
		}
	}

	var decoded ASRSegment
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(segWithWords): %v", err)
	}
	if len(decoded.Words) != 2 {
		t.Fatalf("len(decoded.Words) = %d, want 2", len(decoded.Words))
	}
	if decoded.Words[0] != segWithWords.Words[0] || decoded.Words[1] != segWithWords.Words[1] {
		t.Fatalf("decoded.Words = %+v, want %+v", decoded.Words, segWithWords.Words)
	}

	segWithoutWords := ASRSegment{StartMs: 0, EndMs: 1000, Text: "plain"}
	rawPlain, err := json.Marshal(segWithoutWords)
	if err != nil {
		t.Fatalf("json.Marshal(segWithoutWords): %v", err)
	}
	if strings.Contains(string(rawPlain), `"words"`) {
		t.Fatalf("expected empty Words to be omitted, got %s", string(rawPlain))
	}
}

func TestOpenAICompatASRSegmentWordsPassthrough(t *testing.T) {
	ctx := t.Context()
	audioPath := writeTempAudioFile(t, "words.wav", []byte("RIFFfakewavpayload"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"segments": [
				{
					"start": 1.0,
					"end": 4.5,
					"speaker": "spk_0",
					"text": "hello world",
					"confidence": 0.93,
					"words": [
						{"word": "hello", "start": 1.15, "end": 1.80, "speaker": "spk_0", "probability": 0.98},
						{"word": "   ", "start": 1.80, "end": 1.90},
						{"word": "missing_ts"},
						{"text": "world", "start_ms": 2050, "end_ms": 4200, "speaker": "spk_0", "confidence": 0.91}
					]
				},
				{
					"start": 5.0,
					"end": 7.0,
					"speaker": "spk_1",
					"text": "no words here"
				}
			]
		}`))
	}))
	defer srv.Close()

	asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-words",
		Model:   "whisper-1",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatASR: %v", err)
	}

	segs, err := asr.Transcribe(ctx, ASRRequest{AudioPath: audioPath, Diarize: true})
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if len(segs) != 2 {
		t.Fatalf("len(segs) = %d, want 2", len(segs))
	}
	if len(segs[0].Words) != 2 {
		t.Fatalf("len(segs[0].Words) = %d, want 2: %+v", len(segs[0].Words), segs[0].Words)
	}
	w0 := segs[0].Words[0]
	if w0.Text != "hello" || w0.StartMs != 1150 || w0.EndMs != 1800 || w0.Speaker != "spk_0" || w0.Confidence != 0.98 {
		t.Fatalf("unexpected word[0]: %+v", w0)
	}
	w1 := segs[0].Words[1]
	if w1.Text != "world" || w1.StartMs != 2050 || w1.EndMs != 4200 || w1.Speaker != "spk_0" || w1.Confidence != 0.91 {
		t.Fatalf("unexpected word[1]: %+v", w1)
	}
	if segs[1].Words != nil {
		t.Fatalf("expected segs[1].Words == nil when absent upstream, got %+v", segs[1].Words)
	}
}

func TestOpenAICompatLLMCorrectTranscriptAudioGroundedInputAudio(t *testing.T) {
	ctx := t.Context()

	sampleOgg := SilentProbeOggOpusBytes()
	var (
		gotRawBody []byte
		gotReq     openAIChatRequest
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		gotRawBody, _ = io.ReadAll(r.Body)
		_ = json.Unmarshal(gotRawBody, &gotReq)

		content := `{
			"ops": [
				{
					"seq": 3,
					"action": "rewrite",
					"text": "已经布好了",
					"speaker": "spk_0"
				},
				{
					"seq": 4,
					"action": "split",
					"segments": [
						{"speaker": "spk_0", "text": "前面说", "split_anchor": "前面说"},
						{"speaker": "spk_new_1", "text": "不喊了"}
					]
				},
				{
					"seq": 5,
					"action": "drop",
					"reason": "noise_or_hallucination"
				}
			]
		}`
		b, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-multimodal",
		Model:   "gemini-2.5-pro",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	res, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
		SessionTitle: "现场联调",
		Speakers:     []string{"[我]", "spk_0"},
		Hotwords:     []string{"Seed-ASR"},
		Window: []CorrectionLine{
			{Seq: 3, Speaker: "spk_0", Text: "[Hard Speech]", StartMs: 74_200, EndMs: 81_800, Channel: "right"},
			{Seq: 4, Speaker: "spk_0", Text: "前面说挂了。", StartMs: 82_000, EndMs: 88_500, Channel: "right"},
			{Seq: 5, Speaker: "[我]", Text: "咳咳", StartMs: 89_000, EndMs: 90_500, Channel: "left"},
		},
		AudioData:          sampleOgg,
		AudioFormat:        "", // should default to "ogg"
		AudioWindowStartMs: 0,
		AudioWindowEndMs:   240_000,
		DualTrack:          true,
	})
	if err != nil {
		t.Fatalf("CorrectTranscript(audio): %v", err)
	}

	if len(gotReq.Messages) != 2 {
		t.Fatalf("message count = %d, want 2", len(gotReq.Messages))
	}
	sysPrompt := gotReq.Messages[0].Content
	for _, needle := range []string{"ops", "rewrite", "split", "drop", "spk_new_", "[Hard Speech]", "[Unintelligible Speech]"} {
		if !strings.Contains(sysPrompt, needle) {
			t.Errorf("audio system prompt missing expected protocol rule %q:\n%s", needle, sysPrompt)
		}
	}

	userMsg := gotReq.Messages[1]
	if userMsg.Content != "" {
		t.Fatalf("multimodal user message must serialize content as array parts, not string: %q", userMsg.Content)
	}
	if len(userMsg.Parts) != 2 {
		t.Fatalf("user content parts = %d, want 2: %+v", len(userMsg.Parts), userMsg.Parts)
	}
	if userMsg.Parts[0].Type != "text" ||
		!strings.Contains(userMsg.Parts[0].Text, "[seq=3 | 01:14.2-01:21.8 | right | spk_0]: [Hard Speech]") ||
		!strings.Contains(userMsg.Parts[0].Text, "[seq=5 | 01:29.0-01:30.5 | left | [我]]: 咳咳") {
		t.Fatalf("unexpected text content part: %+v", userMsg.Parts[0])
	}
	if userMsg.Parts[1].Type != "input_audio" || userMsg.Parts[1].InputAudio == nil {
		t.Fatalf("expected input_audio content part, got %+v", userMsg.Parts[1])
	}
	if userMsg.Parts[1].InputAudio.Format != "ogg" {
		t.Fatalf("input_audio.format = %q, want ogg", userMsg.Parts[1].InputAudio.Format)
	}
	decoded, err := base64.StdEncoding.DecodeString(userMsg.Parts[1].InputAudio.Data)
	if err != nil {
		t.Fatalf("decode input_audio.data base64: %v", err)
	}
	if !bytes.Equal(decoded, sampleOgg) || !bytes.HasPrefix(decoded, []byte("OggS")) {
		t.Fatalf("decoded Ogg Opus bytes mismatch: got %x, want %x", decoded, sampleOgg)
	}

	// Verify wire JSON strictly matches OpenAI input_audio schema.
	var wire map[string]any
	if err := json.Unmarshal(gotRawBody, &wire); err != nil {
		t.Fatalf("unmarshal raw wire JSON: %v", err)
	}
	msgs, _ := wire["messages"].([]any)
	userWire, _ := msgs[1].(map[string]any)
	partsWire, ok := userWire["content"].([]any)
	if !ok || len(partsWire) != 2 {
		t.Fatalf("wire user content is not 2-element array: %#v", userWire["content"])
	}
	audioPart, _ := partsWire[1].(map[string]any)
	if audioPart["type"] != "input_audio" {
		t.Fatalf("wire part[1].type = %#v, want input_audio", audioPart["type"])
	}
	ia, _ := audioPart["input_audio"].(map[string]any)
	if ia["format"] != "ogg" || ia["data"] != base64.StdEncoding.EncodeToString(sampleOgg) {
		t.Fatalf("wire input_audio = %#v", ia)
	}

	// Verify parsed ops contain rewrite, split, and drop.
	if len(res.Edits) != 0 {
		t.Fatalf("audio refinement must not populate legacy Edits: %+v", res.Edits)
	}
	if len(res.Ops) != 3 ||
		res.Ops[0].Seq != 3 || res.Ops[0].Action != AudioRefinementActionRewrite || res.Ops[0].Text != "已经布好了" || res.Ops[0].Speaker != "spk_0" ||
		res.Ops[1].Seq != 4 || res.Ops[1].Action != AudioRefinementActionSplit || len(res.Ops[1].Segments) != 2 || res.Ops[1].Segments[1].Speaker != "spk_new_1" ||
		res.Ops[2].Seq != 5 || res.Ops[2].Action != AudioRefinementActionDrop || res.Ops[2].Reason != "noise_or_hallucination" {
		t.Fatalf("unexpected ops: %+v", res.Ops)
	}
}

func TestOpenAICompatLLMProbeAudioGroundedOggOpus(t *testing.T) {
	ctx := t.Context()

	probeBytes := SilentProbeOggOpusBytes()
	if !bytes.HasPrefix(probeBytes, []byte("OggS")) {
		t.Fatalf("SilentProbeOggOpusBytes missing OggS header: %x", probeBytes[:min(4, len(probeBytes))])
	}
	if !bytes.Contains(probeBytes, []byte("OpusHead")) || !bytes.Contains(probeBytes, []byte("OpusTags")) {
		t.Fatalf("SilentProbeOggOpusBytes missing OpusHead/OpusTags headers (len=%d)", len(probeBytes))
	}
	// Mutating the returned slice must not corrupt subsequent calls.
	mutated := SilentProbeOggOpusBytes()
	mutated[0] = 'X'
	if !bytes.Equal(SilentProbeOggOpusBytes(), probeBytes) {
		t.Fatal("SilentProbeOggOpusBytes returned aliased mutable backing array")
	}

	// If ffmpeg is available locally, verify the embedded clip decodes cleanly.
	if _, err := exec.LookPath("ffmpeg"); err == nil {
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-hide_banner", "-loglevel", "error", "-nostdin",
			"-f", "ogg", "-i", "pipe:0", "-f", "null", "-",
		)
		cmd.Stdin = bytes.NewReader(probeBytes)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg failed to decode embedded silent Ogg Opus probe: %v (%s)", err, bytes.TrimSpace(out))
		}
	}

	var (
		lastReq    openAIChatRequest
		failStatus int
		failBody   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastReq = openAIChatRequest{}
		_ = json.Unmarshal(raw, &lastReq)
		if failStatus != 0 {
			w.WriteHeader(failStatus)
			_, _ = w.Write([]byte(failBody))
			return
		}
		b, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": `{"ok":true}`}}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-probe-secret-key",
		Model:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	// 1. Plain connectivity probe sends text "ping" without input_audio.
	if err := llm.Probe(ctx, nil, ""); err != nil {
		t.Fatalf("Probe(text): %v", err)
	}
	if len(lastReq.Messages) != 2 || lastReq.Messages[1].Content != "ping" || len(lastReq.Messages[1].Parts) != 0 {
		t.Fatalf("unexpected text probe message: %+v", lastReq.Messages)
	}

	// 2. Multimodal probe with empty format defaults to "ogg" and attaches valid Ogg Opus bytes.
	if err := llm.Probe(ctx, probeBytes, ""); err != nil {
		t.Fatalf("Probe(ogg): %v", err)
	}
	if len(lastReq.Messages) != 2 || len(lastReq.Messages[1].Parts) != 2 {
		t.Fatalf("unexpected multimodal probe message: %+v", lastReq.Messages)
	}
	audioPart := lastReq.Messages[1].Parts[1]
	if audioPart.Type != "input_audio" || audioPart.InputAudio == nil || audioPart.InputAudio.Format != "ogg" {
		t.Fatalf("unexpected probe input_audio part: %+v", audioPart)
	}
	decoded, err := base64.StdEncoding.DecodeString(audioPart.InputAudio.Data)
	if err != nil || !bytes.Equal(decoded, probeBytes) {
		t.Fatalf("probe input_audio data mismatch (err=%v, len=%d)", err, len(decoded))
	}

	// 3. API error body redacts the configured API key.
	failStatus = http.StatusUnauthorized
	failBody = `{"error":"invalid api key sk-probe-secret-key"}`
	err = llm.Probe(ctx, probeBytes, DefaultAudioGroundedFormat)
	if err == nil || strings.Contains(err.Error(), "sk-probe-secret-key") || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted APIError from Probe, got: %v", err)
	}
}

func TestOpenAICompatLLMCorrectTranscriptAudioUnsupportedTemperatureRetry(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	var sawInputAudioOnRetry atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var wire map[string]any
		_ = json.Unmarshal(raw, &wire)
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"param":"temperature","code":"unsupported_value","message":"temperature is not supported"}}`))
			return
		}
		if _, hasTemp := wire["temperature"]; hasTemp {
			http.Error(w, "temperature should be omitted on retry", http.StatusBadRequest)
			return
		}
		var req openAIChatRequest
		_ = json.Unmarshal(raw, &req)
		if len(req.Messages) == 2 && len(req.Messages[1].Parts) == 2 && req.Messages[1].Parts[1].Type == "input_audio" {
			sawInputAudioOnRetry.Store(true)
		}
		b, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": `{"ops":[]}`}}},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL + "/v1",
		APIKey:  "sk-test",
		Model:   "custom-multimodal-model",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}
	if _, err := llm.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Window:      []CorrectionLine{{Seq: 0, Speaker: "spk_0", Text: "测试"}},
		AudioData:   SilentProbeOggOpusBytes(),
		AudioFormat: DefaultAudioGroundedFormat,
	}); err != nil {
		t.Fatalf("CorrectTranscript retry: %v", err)
	}
	if calls.Load() != 2 || !sawInputAudioOnRetry.Load() {
		t.Fatalf("expected 2 calls with input_audio preserved on retry, got calls=%d sawAudio=%v", calls.Load(), sawInputAudioOnRetry.Load())
	}
}

func TestParseAudioRefinementOpsJSONAndPromptAnchors(t *testing.T) {
	// Schema must serialize cleanly as valid JSON with required ops array.
	schemaBytes, err := json.Marshal(AudioRefinementOpsJSONSchema)
	if err != nil {
		t.Fatalf("marshal AudioRefinementOpsJSONSchema: %v", err)
	}
	if !strings.Contains(string(schemaBytes), `"ops"`) || !strings.Contains(string(schemaBytes), `"split_anchor"`) {
		t.Fatalf("unexpected AudioRefinementOpsJSONSchema JSON: %s", string(schemaBytes))
	}

	// Empty ops array is valid (no changes needed).
	ops, err := ParseAudioRefinementOpsJSON(`{"ops": []}`)
	if err != nil || len(ops) != 0 {
		t.Fatalf("empty ops = (%+v, %v), want ([], nil)", ops, err)
	}

	// Missing or non-array ops must fail.
	for _, bad := range []string{`{}`, `{"ops": null}`, `{"ops": {}}`, `{"edits": []}`} {
		if _, err := ParseAudioRefinementOpsJSON(bad); err == nil {
			t.Fatalf("expected error for invalid ops envelope %s", bad)
		}
	}

	// Polymorphic ops + isolating unknown action / malformed field / negative seq without failing sibling valid ops.
	ops, err = ParseAudioRefinementOpsJSON(`{
		"ops": [
			{"seq": 10, "action": "REWRITE", "text": "整句重写\n带换行", "speaker": " spk_1 "},
			{"seq": 11, "action": "split", "segments": [{"speaker": "spk_0", "text": "前半", "split_anchor": " 前半 "}, {"speaker": "spk_new_1", "text": "后半"}]},
			{"seq": 12, "action": "drop", "reason": " hallucination "},
			{"seq": 13, "action": "merge"},
			{"seq": 14, "action": "rewrite", "text": 123},
			{"seq": -1, "action": "drop"}
		]
	}`)
	if err != nil {
		t.Fatalf("ParseAudioRefinementOpsJSON: %v", err)
	}
	if len(ops) != 6 {
		t.Fatalf("len(ops) = %d, want 6: %+v", len(ops), ops)
	}
	if ops[0].Action != AudioRefinementActionRewrite || ops[0].Text != "整句重写\n带换行" || ops[0].Speaker != "spk_1" {
		t.Fatalf("unexpected op[0]: %+v", ops[0])
	}
	if ops[1].Action != AudioRefinementActionSplit || len(ops[1].Segments) != 2 || ops[1].Segments[0].SplitAnchor != "前半" {
		t.Fatalf("unexpected op[1]: %+v", ops[1])
	}
	if ops[2].Action != AudioRefinementActionDrop || ops[2].Reason != "hallucination" {
		t.Fatalf("unexpected op[2]: %+v", ops[2])
	}
	if ops[3].Seq != 13 || ops[3].Action != "merge" {
		t.Fatalf("unknown action must be preserved with seq for downstream conflict detection, got %+v", ops[3])
	}
	if ops[4].Seq != 14 || ops[4].Action != "invalid" {
		t.Fatalf("malformed op item must be isolated with seq and invalid action, got %+v", ops[4])
	}
	if ops[5].Seq != -1 || ops[5].Action != "invalid" {
		t.Fatalf("negative seq must be isolated as invalid out-of-window op, got %+v", ops[5])
	}

	// Relative time anchor clamping (>= 0) + dual-track vs single-track prompt formatting.
	dualPrompt := BuildCorrectUserPrompt(CorrectTranscriptRequest{
		AudioFormat:        DefaultAudioGroundedFormat,
		AudioWindowStartMs: 240_000,
		AudioWindowEndMs:   480_000,
		DualTrack:          true,
		ContextBefore:      []CorrectionLine{{Seq: 0, Speaker: "spk_0", Text: "前文原句"}},
		Window: []CorrectionLine{
			{Seq: 1, Speaker: "[我]", Text: "左轨台词", StartMs: 239_000, EndMs: 245_200, Channel: "left"},
			{Seq: 2, Speaker: "spk_0", Text: "右轨台词", StartMs: 314_200, EndMs: 321_800, Channel: "right"},
		},
		ContextAfter: []CorrectionLine{{Seq: 3, Speaker: "spk_0", Text: "后文原句"}},
	})
	for _, want := range []string{
		"[seq=0] spk_0: 前文原句",
		"[seq=1 | 00:00.0-00:05.2 | left | [我]]: 左轨台词",
		"[seq=2 | 01:14.2-01:21.8 | right | spk_0]: 右轨台词",
		"[seq=3] spk_0: 后文原句",
		"当前音频切片时长: 04:00.0",
	} {
		if !strings.Contains(dualPrompt, want) {
			t.Fatalf("dualPrompt missing %q:\n%s", want, dualPrompt)
		}
	}

	singlePrompt := BuildCorrectUserPrompt(CorrectTranscriptRequest{
		AudioFormat:        DefaultAudioGroundedFormat,
		AudioWindowStartMs: 240_000,
		AudioWindowEndMs:   480_000,
		DualTrack:          false,
		Window: []CorrectionLine{
			{Seq: 2, Speaker: "spk_0", Text: "单轨台词", StartMs: 250_000, EndMs: 255_000, Channel: "mixed"},
		},
	})
	if !strings.Contains(singlePrompt, "[seq=2 | 00:10.0-00:15.0 | spk_0]: 单轨台词") {
		t.Fatalf("singlePrompt missing expected anchor line:\n%s", singlePrompt)
	}
	if strings.Contains(singlePrompt, "| left |") || strings.Contains(singlePrompt, "| right |") {
		t.Fatalf("singlePrompt unexpectedly included dual-track channel tags:\n%s", singlePrompt)
	}
}
