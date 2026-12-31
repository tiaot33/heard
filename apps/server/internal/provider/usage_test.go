package provider

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenAICompatLLMUsagePassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.UnmarshalRead(r.Body, &req)
		w.Header().Set("Content-Type", "application/json")
		// Return multimodal audio + reasoning + cached usage details.
		_, _ = w.Write([]byte(`{
			"model": "gemini-2.5-flash",
			"choices": [{"message": {"content": "{\"title_suggestion\":\"周会\",\"kind\":\"meeting\",\"summary\":\"讨论预算\",\"key_conclusions\":[\"上线仪表盘\"],\"tags\":[\"ops\"],\"speaker_hints\":[]}"}}],
			"usage": {
				"prompt_tokens": 2000,
				"completion_tokens": 500,
				"total_tokens": 2500,
				"prompt_tokens_details": {
					"cached_tokens": 300,
					"audio_tokens": 800
				},
				"completion_tokens_details": {
					"reasoning_tokens": 180
				}
			}
		}`))
	}))
	defer srv.Close()

	llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Model:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	res, err := llm.Summarize(t.Context(), SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "[我]", StartMs: 0, EndMs: 1000, Text: "讨论预算方案"}},
	})
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if res.Usage.Provider != "openai_compat" || res.Usage.Model != "gemini-2.5-flash" {
		t.Fatalf("unexpected provider/model: %+v", res.Usage)
	}
	if res.Usage.InputTokens != 1200 || res.Usage.AudioInputTokens != 800 || res.Usage.CachedTokens != 300 {
		t.Fatalf("unexpected input tokens breakdown: %+v", res.Usage)
	}
	if res.Usage.OutputTokens != 320 || res.Usage.ReasoningTokens != 180 {
		t.Fatalf("unexpected output tokens breakdown: %+v", res.Usage)
	}
}

func TestOpenAICompatCorrectorUsagePassthrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"model": "gemini-2.5-flash-audio",
			"choices": [{"message": {"content": "{\"ops\":[{\"seq\":1,\"action\":\"rewrite\",\"text\":\"这是一个错字\"}]}"}}],
			"usage": {
				"input_tokens": 1500,
				"output_tokens": 120,
				"input_tokens_details": {
					"text_tokens": 400,
					"audio_tokens": 1100,
					"cached_tokens": 100
				},
				"output_tokens_details": {
					"reasoning_tokens": 40
				}
			}
		}`))
	}))
	defer srv.Close()

	corr, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
		BaseURL: srv.URL,
		APIKey:  "test-key",
		Model:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatLLM: %v", err)
	}

	res, err := corr.CorrectTranscript(t.Context(), CorrectTranscriptRequest{
		Window:      []CorrectionLine{{Seq: 1, Speaker: "[我]", Text: "这是一个误字"}},
		AudioData:   SilentProbeOggOpusBytes(),
		AudioFormat: "ogg",
	})
	if err != nil {
		t.Fatalf("CorrectTranscript: %v", err)
	}
	if res.Usage.Model != "gemini-2.5-flash-audio" {
		t.Fatalf("expected response model override, got %q", res.Usage.Model)
	}
	if res.Usage.InputTokens != 400 || res.Usage.AudioInputTokens != 1100 || res.Usage.CachedTokens != 100 || res.Usage.OutputTokens != 80 || res.Usage.ReasoningTokens != 40 {
		t.Fatalf("unexpected corrector usage: %+v", res.Usage)
	}
}

func TestOpenAICompatEmbeddingUsageMultiBatch(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			_, _ = w.Write([]byte(`{
				"model": "text-embedding-3-small",
				"data": [{"index":0,"embedding":[0.1,0.2]},{"index":1,"embedding":[0.3,0.4]}],
				"usage": {"prompt_tokens": 42, "total_tokens": 42}
			}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"model": "text-embedding-3-small",
			"data": [{"index":0,"embedding":[0.5,0.6]}],
			"usage": {"prompt_tokens": 18, "total_tokens": 18}
		}`))
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
		BaseURL:   srv.URL,
		APIKey:    "test-key",
		Model:     "text-embedding-3-small",
		BatchSize: 2,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}

	res, err := emb.Embed(t.Context(), []string{"a", "b", "c"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if res.Usage.Provider != "openai_compat" || res.Usage.Model != "text-embedding-3-small" || res.Usage.InputTokens != 60 {
		t.Fatalf("unexpected embedding usage: %+v", res.Usage)
	}
}

func TestASRProvidersUsagePassthrough(t *testing.T) {
	audioPath := filepath.Join(t.TempDir(), "sample.ogg")
	if err := os.WriteFile(audioPath, SilentProbeOggOpusBytes(), 0o600); err != nil {
		t.Fatalf("write sample ogg: %v", err)
	}

	t.Run("openai_compat_and_local_infer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"text": "你好世界",
				"duration": 12.5,
				"segments": [{"start": 0.0, "end": 12.5, "text": "你好世界"}],
				"usage": {"type": "tokens", "input_tokens": 300, "output_tokens": 50, "input_token_details": {"text_tokens": 20, "audio_tokens": 280}}
			}`))
		}))
		defer srv.Close()

		asr, err := NewOpenAICompatASR(OpenAICompatASRConfig{
			ProviderName:     "local_infer",
			BaseURL:          srv.URL,
			AllowEmptyAPIKey: true,
			Model:            "vibevoice-asr",
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatASR: %v", err)
		}
		res, err := TranscribeWithUsage(t.Context(), asr, ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("TranscribeWithUsage: %v", err)
		}
		if res.Usage.Provider != "local_infer" || res.Usage.Model != "vibevoice-asr" {
			t.Fatalf("unexpected provider/model: %+v", res.Usage)
		}
		if res.Usage.AudioDurationMs != 12500 || res.Usage.InputTokens != 20 || res.Usage.AudioInputTokens != 280 || res.Usage.OutputTokens != 50 {
			t.Fatalf("unexpected openai ASR usage: %+v", res.Usage)
		}
	})

	t.Run("deepgram", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"metadata": {"duration": 45.2},
				"results": {"utterances": [{"start": 0.0, "end": 4.2, "confidence": 0.99, "transcript": "hello", "speaker": 0}]}
			}`))
		}))
		defer srv.Close()

		asr, err := NewDeepgramASR(DeepgramASRConfig{
			BaseURL: srv.URL,
			APIKey:  "dg-key",
			Model:   "nova-3",
		})
		if err != nil {
			t.Fatalf("NewDeepgramASR: %v", err)
		}
		res, err := TranscribeWithUsage(t.Context(), asr, ASRRequest{AudioPath: audioPath, Diarize: true})
		if err != nil {
			t.Fatalf("TranscribeWithUsage: %v", err)
		}
		if res.Usage.Provider != "deepgram" || res.Usage.Model != "nova-3" || res.Usage.AudioDurationMs != 45200 {
			t.Fatalf("unexpected deepgram usage: %+v", res.Usage)
		}
	})

	t.Run("seed_asr", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Api-Status-Code", "20000000")
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/submit" {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"audio_info": {"duration": 90000},
				"result": {"text": "测试语音", "utterances": [{"text": "测试语音", "start_time": 0, "end_time": 5000}]}
			}`))
		}))
		defer srv.Close()

		asr, err := NewSeedASR(SeedASRConfig{
			BaseURL:      srv.URL,
			APIKey:       "seed-key",
			ResourceID:   "volc.seedasr.auc",
			PollInterval: time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewSeedASR: %v", err)
		}
		res, err := TranscribeWithUsage(t.Context(), asr, ASRRequest{AudioPath: audioPath})
		if err != nil {
			t.Fatalf("TranscribeWithUsage: %v", err)
		}
		if res.Usage.Provider != "seed_asr" || res.Usage.Model != "volc.seedasr.auc" || res.Usage.AudioDurationMs != 90000 {
			t.Fatalf("unexpected seed_asr usage: %+v", res.Usage)
		}
	})
}

func TestClassifyUsageError(t *testing.T) {
	if st, code := ClassifyUsageError(nil); st != "ok" || code != "" {
		t.Fatalf("nil err: got %q/%q", st, code)
	}
	if st, code := ClassifyUsageError(&APIError{StatusCode: 429}); st != "rate_limited" || code != "http_429" {
		t.Fatalf("429 err: got %q/%q", st, code)
	}
	if st, code := ClassifyUsageError(&APIError{StatusCode: 504}); st != "timeout" || code != "http_504" {
		t.Fatalf("504 err: got %q/%q", st, code)
	}
	if st, code := ClassifyUsageError(&APIError{StatusCode: 500}); st != "error" || code != "http_500" {
		t.Fatalf("500 err: got %q/%q", st, code)
	}
	if st, code := ClassifyUsageError(context.DeadlineExceeded); st != "timeout" || code != "deadline_exceeded" {
		t.Fatalf("deadline err: got %q/%q", st, code)
	}
}

func TestOpenAICompatEmbeddingPreservesPartialBatchUsageOnLaterFailure(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "text-embedding-3-small",
				"data": [{"index":0,"embedding":[0.1,0.2]},{"index":1,"embedding":[0.3,0.4]}],
				"usage": {"prompt_tokens": 42000, "total_tokens": 42000}
			}`))
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited"}}`))
	}))
	defer srv.Close()

	emb, err := NewOpenAICompatEmbedding(OpenAICompatEmbeddingConfig{
		BaseURL:   srv.URL,
		APIKey:    "test-key",
		Model:     "text-embedding-3-small",
		BatchSize: 2,
	})
	if err != nil {
		t.Fatalf("NewOpenAICompatEmbedding: %v", err)
	}

	res, err := emb.Embed(t.Context(), []string{"a", "b", "c"})
	if err == nil {
		t.Fatal("expected error from batch 2 429")
	}
	if res.Usage.Provider != "openai_compat" || res.Usage.Model != "text-embedding-3-small" {
		t.Fatalf("expected provider/model preserved on partial failure, got %+v", res.Usage)
	}
	if res.Usage.InputTokens != 42000 {
		t.Fatalf("expected batch 1 input_tokens=42000 preserved, got %d", res.Usage.InputTokens)
	}
}

func TestOpenAICompatLLMPreservesUsageOnBusinessValidationFailure(t *testing.T) {
	t.Run("summarize_missing_summary", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "gemini-2.5-flash",
				"choices": [{"message": {"content": "{\"title_suggestion\":\"标题\",\"summary\":\"\"}"}}],
				"usage": {"prompt_tokens": 500, "completion_tokens": 100, "total_tokens": 600}
			}`))
		}))
		defer srv.Close()

		llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL: srv.URL,
			APIKey:  "test-key",
			Model:   "gemini-2.5-flash",
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatLLM: %v", err)
		}
		res, err := llm.Summarize(t.Context(), SummarizeRequest{
			Lines: []TranscriptLine{{Speaker: "[我]", StartMs: 0, EndMs: 1000, Text: "测试内容"}},
		})
		if err == nil {
			t.Fatal("expected missing summary validation error")
		}
		if res.Usage.InputTokens != 500 || res.Usage.OutputTokens != 100 || res.Usage.Model != "gemini-2.5-flash" {
			t.Fatalf("expected usage preserved on validation failure, got %+v", res.Usage)
		}
	})

	t.Run("correct_invalid_edits_schema", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"model": "gpt-4o-mini",
				"choices": [{"message": {"content": "{\"wrong_field\":true}"}}],
				"usage": {"prompt_tokens": 800, "completion_tokens": 60, "total_tokens": 860}
			}`))
		}))
		defer srv.Close()

		llm, err := NewOpenAICompatLLM(OpenAICompatLLMConfig{
			BaseURL: srv.URL,
			APIKey:  "test-key",
			Model:   "gpt-4o-mini",
		})
		if err != nil {
			t.Fatalf("NewOpenAICompatLLM: %v", err)
		}
		res, err := llm.CorrectTranscript(t.Context(), CorrectTranscriptRequest{
			Window: []CorrectionLine{{Seq: 1, Speaker: "[我]", Text: "测试文本"}},
		})
		if err == nil {
			t.Fatal("expected invalid edits schema error")
		}
		if res.Usage.InputTokens != 800 || res.Usage.OutputTokens != 60 || res.Usage.Model != "gpt-4o-mini" {
			t.Fatalf("expected usage preserved on correction schema error, got %+v", res.Usage)
		}
	})
}

func TestExtractOpenAIUsageCacheAndTotalFallback(t *testing.T) {
	u1 := extractOpenAIUsage(&openAIUsageRaw{
		PromptTokens:         1000,
		CompletionTokens:     250,
		PromptCacheHitTokens: 600,
	})
	if u1.InputTokens != 1000 || u1.OutputTokens != 250 || u1.CachedTokens != 600 {
		t.Fatalf("unexpected DeepSeek cache extraction: %+v", u1)
	}

	u2 := extractOpenAIUsage(&openAIUsageRaw{
		TotalTokens:          900,
		CompletionTokens:     200,
		CacheReadInputTokens: 300,
	})
	if u2.InputTokens != 700 || u2.OutputTokens != 200 || u2.CachedTokens != 300 {
		t.Fatalf("unexpected total_tokens fallback extraction: %+v", u2)
	}
}
