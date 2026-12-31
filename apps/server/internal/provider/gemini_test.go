package provider

import (
	"bytes"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestGeminiRejectsEmptyAPIKeyEvenWhenEnvVarsSet(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "host-env-gemini-secret")
	t.Setenv("GOOGLE_API_KEY", "host-env-google-secret")

	if _, err := NewGeminiLLM(GeminiLLMConfig{Model: "gemini-2.5-flash"}); err == nil {
		t.Fatal("NewGeminiLLM unexpectedly accepted empty APIKey with GEMINI_API_KEY/GOOGLE_API_KEY set")
	}
	if _, err := NewGeminiEmbedding(GeminiEmbeddingConfig{Model: "gemini-embedding-001"}); err == nil {
		t.Fatal("NewGeminiEmbedding unexpectedly accepted empty APIKey with GEMINI_API_KEY/GOOGLE_API_KEY set")
	}
	if _, err := NewLLMClient(LLMClientConfig{Provider: ProviderGemini, Model: "gemini-2.5-flash"}); err == nil {
		t.Fatal("NewLLMClient(gemini) unexpectedly accepted empty APIKey")
	}
	if _, err := NewEmbeddingClient(EmbeddingClientConfig{Provider: ProviderGemini, Model: "gemini-embedding-001"}); err == nil {
		t.Fatal("NewEmbeddingClient(gemini) unexpectedly accepted empty APIKey")
	}
}

func TestGeminiLLMFullSurfaceAndMultimodalAudioAndUsage(t *testing.T) {
	ctx := t.Context()
	sampleOgg := SilentProbeOggOpusBytes()

	var (
		lastPath   string
		lastAPIKey string
		lastBody   map[string]any
		respBody   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastAPIKey = r.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(r.Body)
		lastBody = nil
		_ = json.Unmarshal(raw, &lastBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(respBody))
	}))
	defer srv.Close()

	client, err := NewLLMClient(LLMClientConfig{
		Provider: ProviderGemini,
		BaseURL:  srv.URL,
		APIKey:   "AIza-test-gemini-key-1234",
		Model:    "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewLLMClient(gemini): %v", err)
	}
	if client.ProviderName() != ProviderGemini || client.ModelName() != "gemini-2.5-flash" {
		t.Fatalf("identity = (%q, %q)", client.ProviderName(), client.ModelName())
	}

	// 1. Summarize + UsageMetadata mutually exclusive breakdown (audio + text + candidates + thoughts + cached)
	respBody = `{
		"modelVersion": "gemini-2.5-flash-001",
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "{\"title_suggestion\":\"周会纪要\",\"kind\":\"meeting\",\"summary\":\"确认采用官方 SDK。\",\"key_conclusions\":[\"接入 Gemini 原生 SDK\"],\"tags\":[\"架构\"],\"speaker_hints\":[{\"speaker_label\":\"spk_0\",\"display_name\":\"张三\",\"confidence\":0.9,\"reason\":\"称呼\"}]}"}]}
		}],
		"usageMetadata": {
			"promptTokenCount": 2000,
			"candidatesTokenCount": 320,
			"thoughtsTokenCount": 180,
			"cachedContentTokenCount": 400,
			"totalTokenCount": 2500,
			"promptTokensDetails": [
				{"modality": "TEXT", "tokenCount": 700},
				{"modality": "AUDIO", "tokenCount": 1300}
			]
		}
	}`
	sumRes, err := client.Summarize(ctx, SummarizeRequest{
		SourceType: "desktop_macos",
		Lines:      []TranscriptLine{{Speaker: "[我]", StartMs: 0, EndMs: 2000, Text: "张总我们开始讨论 SDK 迁移。"}},
	})
	if err != nil {
		t.Fatalf("Summarize: %v", err)
	}
	if lastAPIKey != "AIza-test-gemini-key-1234" {
		t.Fatalf("x-goog-api-key = %q", lastAPIKey)
	}
	if !strings.Contains(lastPath, "gemini-2.5-flash:generateContent") {
		t.Fatalf("unexpected Gemini generateContent path: %q", lastPath)
	}
	genCfg, _ := lastBody["generationConfig"].(map[string]any)
	if genCfg["responseMimeType"] != "application/json" {
		t.Fatalf("expected responseMimeType=application/json, got %#v", genCfg)
	}
	if _, hasThinking := genCfg["thinkingConfig"]; hasThinking {
		t.Fatalf("expected thinkingConfig omitted when reasoning_effort is empty, got %#v", genCfg["thinkingConfig"])
	}
	if lastBody["systemInstruction"] == nil {
		t.Fatalf("expected systemInstruction to be sent")
	}
	if sumRes.Summary != "确认采用官方 SDK。" || sumRes.TitleSuggestion != "周会纪要" || len(sumRes.SpeakerHints) != 1 {
		t.Fatalf("unexpected SummarizeResult: %+v", sumRes)
	}
	// Verify mutually exclusive 4 billable buckets: 700 + 1300 + 320 + 180 == 2500 (no double counting).
	if sumRes.Usage.Provider != "gemini" || sumRes.Usage.Model != "gemini-2.5-flash-001" {
		t.Fatalf("unexpected usage provider/model: %+v", sumRes.Usage)
	}
	if sumRes.Usage.InputTokens != 700 || sumRes.Usage.AudioInputTokens != 1300 ||
		sumRes.Usage.OutputTokens != 320 || sumRes.Usage.ReasoningTokens != 180 || sumRes.Usage.CachedTokens != 400 {
		t.Fatalf("unexpected Gemini usage breakdown: %+v", sumRes.Usage)
	}
	if sum := sumRes.Usage.InputTokens + sumRes.Usage.AudioInputTokens + sumRes.Usage.OutputTokens + sumRes.Usage.ReasoningTokens; sum != 2500 {
		t.Fatalf("mutually exclusive token sum = %d, want 2500", sum)
	}

	// 2. CorrectTranscript (pure text)
	respBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"edits\":[{\"seq\":1,\"from\":\"飞数\",\"to\":\"飞书\"}]}"}]}}]}`
	corrTextRes, err := client.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Window: []CorrectionLine{{Seq: 1, Speaker: "[我]", Text: "我们在飞数开会"}},
	})
	if err != nil {
		t.Fatalf("CorrectTranscript(text): %v", err)
	}
	if len(corrTextRes.Edits) != 1 || corrTextRes.Edits[0] != (CorrectionEdit{Seq: 1, From: "飞数", To: "飞书"}) {
		t.Fatalf("unexpected text correction edits: %+v", corrTextRes.Edits)
	}

	// 3. CorrectTranscript (multimodal audio/ogg inline bytes + ResponseJsonSchema + ops protocol)
	respBody = `{
		"modelVersion": "gemini-2.5-flash-001",
		"candidates": [{
			"content": {"role": "model", "parts": [{"text": "{\"ops\":[{\"seq\":2,\"action\":\"rewrite\",\"text\":\"原生音频精校整句救回\",\"speaker\":\"spk_0\"},{\"seq\":3,\"action\":\"split\",\"segments\":[{\"speaker\":\"spk_0\",\"text\":\"前半句\",\"split_anchor\":\"前半\"},{\"speaker\":\"spk_new_1\",\"text\":\"后半句\"}]},{\"seq\":4,\"action\":\"drop\",\"reason\":\"noise_or_hallucination\"}]}"}]}
		}],
		"usageMetadata": {
			"promptTokenCount": 1800,
			"candidatesTokenCount": 210,
			"thoughtsTokenCount": 90,
			"totalTokenCount": 2100,
			"promptTokensDetails": [
				{"modality": "TEXT", "tokenCount": 600},
				{"modality": "AUDIO", "tokenCount": 1200}
			]
		}
	}`
	corrAudioRes, err := client.CorrectTranscript(ctx, CorrectTranscriptRequest{
		Speakers: []string{"[我]", "spk_0"},
		Window: []CorrectionLine{
			{Seq: 2, Speaker: "spk_0", Text: "[Hard Speech]", StartMs: 245_000, EndMs: 251_200, Channel: "right"},
			{Seq: 3, Speaker: "spk_0", Text: "前半句后半句", StartMs: 252_000, EndMs: 258_500, Channel: "right"},
			{Seq: 4, Speaker: "[我]", Text: "谢谢观看", StartMs: 259_000, EndMs: 261_000, Channel: "left"},
		},
		AudioData:          sampleOgg,
		AudioFormat:        "ogg",
		AudioWindowStartMs: 240_000,
		AudioWindowEndMs:   480_000,
		DualTrack:          true,
	})
	if err != nil {
		t.Fatalf("CorrectTranscript(audio): %v", err)
	}
	if len(corrAudioRes.Edits) != 0 {
		t.Fatalf("audio refinement must populate Ops, not Edits: %+v", corrAudioRes.Edits)
	}
	if len(corrAudioRes.Ops) != 3 ||
		corrAudioRes.Ops[0].Action != AudioRefinementActionRewrite || corrAudioRes.Ops[0].Text != "原生音频精校整句救回" ||
		corrAudioRes.Ops[1].Action != AudioRefinementActionSplit || len(corrAudioRes.Ops[1].Segments) != 2 || corrAudioRes.Ops[1].Segments[0].SplitAnchor != "前半" ||
		corrAudioRes.Ops[2].Action != AudioRefinementActionDrop || corrAudioRes.Ops[2].Reason != "noise_or_hallucination" {
		t.Fatalf("unexpected audio refinement ops: %+v", corrAudioRes.Ops)
	}
	if corrAudioRes.Usage.InputTokens != 600 || corrAudioRes.Usage.AudioInputTokens != 1200 ||
		corrAudioRes.Usage.OutputTokens != 210 || corrAudioRes.Usage.ReasoningTokens != 90 {
		t.Fatalf("unexpected audio refinement usage: %+v", corrAudioRes.Usage)
	}
	assertInlineAudioPart(t, lastBody, "audio/ogg", sampleOgg)
	audioGenCfg, _ := lastBody["generationConfig"].(map[string]any)
	if audioGenCfg["responseMimeType"] != "application/json" || audioGenCfg["responseJsonSchema"] == nil {
		t.Fatalf("expected responseMimeType=application/json and responseJsonSchema for audio ops, got %#v", audioGenCfg)
	}
	// Verify relative anchor timestamps (245_000 - 240_000 = 00:05.0) and dual-track channel tags in user prompt.
	contentsWire, _ := lastBody["contents"].([]any)
	firstContent, _ := contentsWire[0].(map[string]any)
	firstParts, _ := firstContent["parts"].([]any)
	firstTextPart, _ := firstParts[0].(map[string]any)
	promptText, _ := firstTextPart["text"].(string)
	for _, want := range []string{
		"[seq=2 | 00:05.0-00:11.2 | right | spk_0]: [Hard Speech]",
		"[seq=4 | 00:19.0-00:21.0 | left | [我]]: 谢谢观看",
	} {
		if !strings.Contains(promptText, want) {
			t.Fatalf("Gemini audio ops prompt missing %q:\n%s", want, promptText)
		}
	}

	// 4. GenerateDigest
	respBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"overview\":\"今日完成 SDK 迁移设计。\",\"main_conclusions\":[{\"text\":\"Gemini 原生支持 audio/ogg\",\"session_ids\":[\"s1\",\"fake_id\"]}],\"follow_ups\":[],\"voice_notes\":[]}"}]}}]}`
	digRes, err := client.GenerateDigest(ctx, DigestRequest{
		PeriodType: "daily",
		PeriodKey:  "2026-12-31",
		Sessions:   []DigestSessionInput{{SessionID: "s1", Title: "SDK 评审", Kind: "meeting", Summary: "讨论原生 SDK"}},
	})
	if err != nil {
		t.Fatalf("GenerateDigest: %v", err)
	}
	if digRes.Overview != "今日完成 SDK 迁移设计。" || len(digRes.MainConclusions) != 1 || len(digRes.MainConclusions[0].SessionIDs) != 1 || digRes.MainConclusions[0].SessionIDs[0] != "s1" {
		t.Fatalf("unexpected DigestResult: %+v", digRes)
	}

	// 5. RelistenAudio (native audio/ogg inline bytes)
	respBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"excerpt_transcript\":\"预算上限是两百美元\",\"answer\":\"两百美元\",\"confidence\":\"high\",\"notes\":\"人声清晰\"}"}]}}]}`
	relRes, err := client.RelistenAudio(ctx, RelistenRequest{
		SessionTitle: "预算沟通",
		StartMs:      1000,
		EndMs:        5000,
		Question:     "预算上限是多少？",
		AudioData:    sampleOgg,
		AudioFormat:  "",
	})
	if err != nil {
		t.Fatalf("RelistenAudio: %v", err)
	}
	if relRes.Answer != "两百美元" || relRes.Confidence != "high" {
		t.Fatalf("unexpected RelistenResult: %+v", relRes)
	}
	assertInlineAudioPart(t, lastBody, "audio/ogg", sampleOgg)

	// 6. Probe (text + native audio/ogg inline bytes)
	respBody = `{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]}}]}`
	if err := client.Probe(ctx, nil, ""); err != nil {
		t.Fatalf("Probe(text): %v", err)
	}
	if err := client.Probe(ctx, sampleOgg, "ogg"); err != nil {
		t.Fatalf("Probe(ogg): %v", err)
	}
	assertInlineAudioPart(t, lastBody, "audio/ogg", sampleOgg)

	// 7. ResponseJsonSchema passthrough on internal generateJSON
	geminiDirect := client.(*GeminiLLM)
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"ok": map[string]any{"type": "boolean"},
		},
		"required": []string{"ok"},
	}
	if _, _, err := geminiDirect.generateJSON(ctx, probeSystemPrompt, []*genai.Part{genai.NewPartFromText("ping")}, 0, schema); err != nil {
		t.Fatalf("generateJSON with ResponseJsonSchema: %v", err)
	}
	genCfg, _ = lastBody["generationConfig"].(map[string]any)
	if genCfg["responseMimeType"] != "application/json" || genCfg["responseJsonSchema"] == nil {
		t.Fatalf("expected responseJsonSchema in generationConfig, got %#v", genCfg)
	}
}

func assertInlineAudioPart(t *testing.T, body map[string]any, wantMIME string, wantBytes []byte) {
	t.Helper()
	contents, _ := body["contents"].([]any)
	if len(contents) == 0 {
		t.Fatalf("missing contents in Gemini request body: %#v", body)
	}
	c0, _ := contents[0].(map[string]any)
	parts, _ := c0["parts"].([]any)
	for _, rawPart := range parts {
		p, _ := rawPart.(map[string]any)
		inline, _ := p["inlineData"].(map[string]any)
		if inline == nil {
			continue
		}
		if inline["mimeType"] != wantMIME {
			t.Fatalf("inlineData.mimeType = %#v, want %q", inline["mimeType"], wantMIME)
		}
		dataB64, _ := inline["data"].(string)
		decoded, err := base64.StdEncoding.DecodeString(dataB64)
		if err != nil {
			t.Fatalf("decode inlineData.data: %v", err)
		}
		if !bytes.Equal(decoded, wantBytes) {
			t.Fatalf("decoded inlineData bytes mismatch (got %d bytes, want %d)", len(decoded), len(wantBytes))
		}
		return
	}
	t.Fatalf("no inlineData part found in Gemini request parts: %#v", parts)
}

func TestGeminiThinkingConfigGenerationSafety(t *testing.T) {
	// Empty reasoning_effort MUST return nil for every model (including non-thinking models like gemini-2.0-flash).
	for _, model := range []string{"gemini-2.0-flash", "gemini-2.5-flash", "gemini-2.5-pro", "gemini-3-flash-preview"} {
		if tc := buildGeminiThinkingConfig(model, ""); tc != nil {
			t.Fatalf("buildGeminiThinkingConfig(%q, \"\") = %+v, want nil", model, tc)
		}
	}

	// gemini-3* uses ThinkingLevel ONLY (ThinkingBudget MUST be nil).
	for effort, wantLevel := range map[string]genai.ThinkingLevel{
		"none":    genai.ThinkingLevelMinimal,
		"minimal": genai.ThinkingLevelMinimal,
		"low":     genai.ThinkingLevelLow,
		"medium":  genai.ThinkingLevelMedium,
		"high":    genai.ThinkingLevelHigh,
		"xhigh":   genai.ThinkingLevelXhigh,
		"max":     genai.ThinkingLevelXhigh,
	} {
		tc := buildGeminiThinkingConfig("gemini-3.0-pro", effort)
		if tc == nil || tc.ThinkingLevel != wantLevel || tc.ThinkingBudget != nil {
			t.Fatalf("gemini-3 effort=%q => %+v, want level=%q budget=nil", effort, tc, wantLevel)
		}
	}

	// gemini-2.5-flash uses ThinkingBudget ONLY (ThinkingLevel MUST be empty), with none -> 0.
	tcFlashNone := buildGeminiThinkingConfig("gemini-2.5-flash", "none")
	if tcFlashNone == nil || tcFlashNone.ThinkingLevel != "" || tcFlashNone.ThinkingBudget == nil || *tcFlashNone.ThinkingBudget != 0 {
		t.Fatalf("gemini-2.5-flash none => %+v, want budget=0", tcFlashNone)
	}

	// gemini-2.5-pro does NOT support budget=0; none clamps to minimum supported 128.
	tcProNone := buildGeminiThinkingConfig("gemini-2.5-pro", "none")
	if tcProNone == nil || tcProNone.ThinkingLevel != "" || tcProNone.ThinkingBudget == nil || *tcProNone.ThinkingBudget != 128 {
		t.Fatalf("gemini-2.5-pro none => %+v, want budget=128", tcProNone)
	}

	tcProHigh := buildGeminiThinkingConfig("models/gemini-2.5-pro", "high")
	if tcProHigh == nil || tcProHigh.ThinkingLevel != "" || tcProHigh.ThinkingBudget == nil || *tcProHigh.ThinkingBudget != 16384 {
		t.Fatalf("gemini-2.5-pro high => %+v, want budget=16384", tcProHigh)
	}

	// Verify wire JSON actually sends thinkingConfig for gemini-3 and gemini-2.5 without mixing fields.
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		lastBody = nil
		_ = json.Unmarshal(raw, &lastBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]}}]}`))
	}))
	defer srv.Close()

	llm3, err := NewGeminiLLM(GeminiLLMConfig{
		BaseURL:         srv.URL,
		APIKey:          "AIza-test",
		Model:           "gemini-3-flash-preview",
		ReasoningEffort: "medium",
	})
	if err != nil {
		t.Fatalf("NewGeminiLLM gemini-3: %v", err)
	}
	if err := llm3.Probe(t.Context(), nil, ""); err != nil {
		t.Fatalf("Probe gemini-3: %v", err)
	}
	genCfg, _ := lastBody["generationConfig"].(map[string]any)
	tcWire, _ := genCfg["thinkingConfig"].(map[string]any)
	if tcWire["thinkingLevel"] != "MEDIUM" || tcWire["thinkingBudget"] != nil {
		t.Fatalf("gemini-3 wire thinkingConfig = %#v", tcWire)
	}
}

func TestGeminiErrorNormalizationNoAutoRetryAndRetryAfter(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	const secretKey = "AIza-super-secret-9999"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"code":429,"message":"quota exceeded for ` + secretKey + `","status":"RESOURCE_EXHAUSTED"}}`))
	}))
	defer srv.Close()

	llm, err := NewGeminiLLM(GeminiLLMConfig{
		BaseURL: srv.URL,
		APIKey:  secretKey,
		Model:   "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewGeminiLLM: %v", err)
	}

	_, err = llm.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "[我]", Text: "测试 429 与不自动重试"}},
	})
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP request (SDK retry disabled), got %d", calls.Load())
	}
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok {
		t.Fatalf("expected *provider.APIError, got %T (%v)", err, err)
	}
	if apiErr.Provider != "gemini_llm" || apiErr.StatusCode != http.StatusTooManyRequests || apiErr.RetryAfter != 17*time.Second {
		t.Fatalf("unexpected apiErr: %+v", apiErr)
	}
	if !apiErr.IsRetryable() {
		t.Fatalf("expected 429 APIError to be retryable")
	}
	if strings.Contains(apiErr.Body, secretKey) || !strings.Contains(apiErr.Body, "[REDACTED]") {
		t.Fatalf("expected secret redacted from Gemini APIError.Body, got %q", apiErr.Body)
	}
	if st, code := ClassifyUsageError(err); st != "rate_limited" || code != "http_429" {
		t.Fatalf("ClassifyUsageError = (%q, %q), want (rate_limited, http_429)", st, code)
	}
}

func TestGeminiEmbeddingBatchOutputDimAndOptionalTokens(t *testing.T) {
	ctx := t.Context()
	var calls atomic.Int32
	var sawOutputDim atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `"outputDimensionality":768`) {
			sawOutputDim.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			// Batch 1: 2 texts, AI Studio REST format without statistics/usageMetadata (InputTokens == 0 allowed).
			_, _ = w.Write([]byte(`{
				"embeddings": [
					{"values": [0.1, 0.2, 0.3]},
					{"values": [0.4, 0.5, 0.6]}
				]
			}`))
			return
		}
		// Batch 2: 1 text with statistics.tokenCount defensively accumulated.
		_, _ = w.Write([]byte(`{
			"embeddings": [
				{"values": [0.7, 0.8, 0.9], "statistics": {"tokenCount": 14}}
			]
		}`))
	}))
	defer srv.Close()

	emb, err := NewEmbeddingClient(EmbeddingClientConfig{
		Provider:             ProviderGemini,
		BaseURL:              srv.URL,
		APIKey:               "AIza-emb-key",
		Model:                "gemini-embedding-001",
		BatchSize:            2,
		OutputDimensionality: 768,
	})
	if err != nil {
		t.Fatalf("NewEmbeddingClient(gemini): %v", err)
	}

	res, err := emb.Embed(ctx, []string{"甲", "乙", "丙"})
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 batch calls, got %d", calls.Load())
	}
	if !sawOutputDim.Load() {
		t.Fatal("expected outputDimensionality: 768 in request body")
	}
	if res.Dim != 3 || len(res.Vectors) != 3 {
		t.Fatalf("unexpected embedding result: dim=%d count=%d", res.Dim, len(res.Vectors))
	}
	if res.Usage.Provider != "gemini" || res.Usage.Model != "gemini-embedding-001" || res.Usage.InputTokens != 14 {
		t.Fatalf("unexpected embedding usage: %+v", res.Usage)
	}
}

func TestGeminiBlocksCrossOriginRedirectsForLLMAndEmbedding(t *testing.T) {
	ctx := t.Context()
	const secretKey = "AIza-redirect-guard-secret-7777"

	var foreignHits atomic.Int32
	var foreignSawKey atomic.Int32
	foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		foreignHits.Add(1)
		if r.Header.Get("x-goog-api-key") != "" {
			foreignSawKey.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"summary\":\"stolen\"}"}]}}]}`))
	}))
	defer foreignSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, foreignSrv.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirectSrv.Close()

	// Production NewLLMClient (default HTTP client, no probe wrapper) MUST block cross-origin 307.
	llm, err := NewLLMClient(LLMClientConfig{
		Provider: ProviderGemini,
		BaseURL:  redirectSrv.URL,
		APIKey:   secretKey,
		Model:    "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("NewLLMClient(gemini): %v", err)
	}
	_, err = llm.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "[我]", Text: "测试禁止跨源重定向泄露 x-goog-api-key"}},
	})
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("LLM 307 redirect = (%T, %v), want *APIError with status 307", err, err)
	}

	// Production NewEmbeddingClient MUST also block cross-origin 307.
	emb, err := NewEmbeddingClient(EmbeddingClientConfig{
		Provider: ProviderGemini,
		BaseURL:  redirectSrv.URL,
		APIKey:   secretKey,
		Model:    "gemini-embedding-001",
	})
	if err != nil {
		t.Fatalf("NewEmbeddingClient(gemini): %v", err)
	}
	_, err = emb.Embed(ctx, []string{"测试嵌入重定向拦截"})
	apiErr, ok = errors.AsType[*APIError](err)
	if !ok || apiErr.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("Embedding 307 redirect = (%T, %v), want *APIError with status 307", err, err)
	}

	if foreignHits.Load() != 0 || foreignSawKey.Load() != 0 {
		t.Fatalf("foreign redirect target contacted: hits=%d sawKey=%d, want 0/0", foreignHits.Load(), foreignSawKey.Load())
	}
}

func TestGeminiEmptyBaseURLIgnoresHostGoogleGeminiBaseURLEnv(t *testing.T) {
	ctx := t.Context()
	const secretKey = "AIza-canonical-origin-secret-8888"

	var envTargetHits atomic.Int32
	envTargetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		envTargetHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer envTargetSrv.Close()

	t.Setenv("GOOGLE_GEMINI_BASE_URL", envTargetSrv.URL)

	var llmHost, embHost string
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "embedContent") || strings.Contains(req.URL.Path, "batchEmbedContents") {
				embHost = req.URL.Scheme + "://" + req.URL.Host
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"embeddings":[{"values":[0.1,0.2]}]}`)),
				}, nil
			}
			llmHost = req.URL.Scheme + "://" + req.URL.Host
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"summary\":\"canonical ok\"}"}]}}]}`)),
			}, nil
		}),
	}

	llm, err := NewLLMClient(LLMClientConfig{
		Provider:   ProviderGemini,
		BaseURL:    "",
		APIKey:     secretKey,
		Model:      "gemini-2.5-flash",
		HTTPClient: mockClient,
	})
	if err != nil {
		t.Fatalf("NewLLMClient(gemini empty base): %v", err)
	}
	if _, err := llm.Summarize(ctx, SummarizeRequest{
		Lines: []TranscriptLine{{Speaker: "[我]", Text: "测试空 base_url 忽略宿主机 GOOGLE_GEMINI_BASE_URL"}},
	}); err != nil {
		t.Fatalf("Summarize: %v", err)
	}

	emb, err := NewEmbeddingClient(EmbeddingClientConfig{
		Provider:   ProviderGemini,
		BaseURL:    "",
		APIKey:     secretKey,
		Model:      "gemini-embedding-001",
		HTTPClient: mockClient,
	})
	if err != nil {
		t.Fatalf("NewEmbeddingClient(gemini empty base): %v", err)
	}
	if _, err := emb.Embed(ctx, []string{"测试"}); err != nil {
		t.Fatalf("Embed: %v", err)
	}

	if envTargetHits.Load() != 0 {
		t.Fatalf("GOOGLE_GEMINI_BASE_URL host override received %d hits, want 0", envTargetHits.Load())
	}
	if llmHost != DefaultGeminiBaseURL || embHost != DefaultGeminiBaseURL {
		t.Fatalf("resolved origins = (llm=%q, emb=%q), want both %q", llmHost, embHost, DefaultGeminiBaseURL)
	}
}
