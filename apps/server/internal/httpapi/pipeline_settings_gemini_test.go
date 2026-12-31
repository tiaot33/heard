package httpapi

import (
	"bytes"
	"encoding/base64"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/config"
)

func TestPipelineSettingsGeminiEmptyBaseURLProbeHotSwapAndCrossOriginGuards(t *testing.T) {
	t.Parallel()

	var attackerHits atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]}}]}`))
	}))
	t.Cleanup(attackerSrv.Close)

	var (
		geminiAudioProbes atomic.Int32
		geminiTextProbes  atomic.Int32
		echoErrorMode     atomic.Bool
	)
	const geminiKey = "AIza-gemini-live-secret-5555"
	mockGeminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-goog-api-key")
		raw, _ := io.ReadAll(r.Body)
		if echoErrorMode.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"invalid x-goog-api-key ` + key + `","status":"UNAUTHENTICATED"}}`))
			return
		}
		if key != geminiKey {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"code":401,"message":"bad key","status":"UNAUTHENTICATED"}}`))
			return
		}
		if bytes.Contains(raw, []byte(`"inlineData"`)) {
			var body map[string]any
			if err := json.Unmarshal(raw, &body); err == nil {
				contents, _ := body["contents"].([]any)
				if len(contents) > 0 {
					c0, _ := contents[0].(map[string]any)
					parts, _ := c0["parts"].([]any)
					for _, rawPart := range parts {
						p, _ := rawPart.(map[string]any)
						if inl, ok := p["inlineData"].(map[string]any); ok {
							mime, _ := inl["mimeType"].(string)
							dataB64, _ := inl["data"].(string)
							decoded, decErr := base64.StdEncoding.DecodeString(dataB64)
							if mime == "audio/ogg" && decErr == nil && bytes.HasPrefix(decoded, []byte("OggS")) {
								geminiAudioProbes.Add(1)
							}
						}
					}
				}
			}
		} else {
			geminiTextProbes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"ok\":true}"}]}}]}`))
	}))
	t.Cleanup(mockGeminiSrv.Close)

	baseCfg, err := config.LoadLookup(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.LoadLookup: %v", err)
	}
	var lastApplied config.Config
	ts, _, _, token := setupPipelineSettingsHTTPTest(t, baseCfg, func(nextCfg config.Config) (func(), error) {
		return func() {
			lastApplied = nextCfg
		}, nil
	})
	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	doJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	// 1. Save Gemini with empty base_url -> hot-swaps cleanly, readiness flags true, secret masked.
	code, raw := doJSON(http.MethodPut, "/api/v1/settings/pipeline", `{
		"llm": {"provider": "gemini", "base_url": "", "api_key": "`+geminiKey+`", "model": "gemini-2.5-flash"},
		"correction": {"enabled": true, "audio_grounded": true, "audio_mode": "auto"}
	}`)
	if code != http.StatusOK {
		t.Fatalf("PUT gemini empty base_url status=%d body=%s", code, raw)
	}
	if strings.Contains(string(raw), geminiKey) {
		t.Fatalf("PUT response leaked Gemini API key: %s", raw)
	}
	var snap PipelineSettingsResponse
	if err := json.Unmarshal(raw, &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.LLM.Provider != "gemini" || snap.LLM.ProviderSource != "db" ||
		!snap.Readiness.LLMReady || !snap.Readiness.CorrectionReady || !snap.Readiness.AudioGroundedReady ||
		snap.Correction.Provider != "" || snap.Correction.ProviderEffective != "gemini" ||
		snap.Correction.ProviderSource != "default" {
		t.Fatalf("unexpected Gemini snapshot: %+v", snap)
	}
	if lastApplied.EffectiveLLMProvider() != config.CloudProviderGemini || lastApplied.LLMBaseURL != "" {
		t.Fatalf("applyHook config = (prov=%q, base=%q)", lastApplied.EffectiveLLMProvider(), lastApplied.LLMBaseURL)
	}

	// 2. Cross-origin exfiltration guard: saved gemini + empty base_url -> changing base_url to attacker
	//    OR switching provider to openai_compat without explicit new key MUST be blocked on BOTH PUT and /test!
	for _, tc := range []struct {
		name string
		body string
	}{
		{"put_llm_foreign_url", `{"llm":{"provider":"gemini","base_url":"` + attackerSrv.URL + `"}}`},
		{"put_llm_switch_provider_same_host", `{"llm":{"provider":"openai_compat","base_url":"https://generativelanguage.googleapis.com/v1beta/openai"}}`},
		{"put_corr_switch_provider_no_key", `{"correction":{"provider":"openai_compat","base_url":"` + attackerSrv.URL + `/v1","model":"gpt-4o-mini"}}`},
	} {
		code, raw := doJSON(http.MethodPut, "/api/v1/settings/pipeline", tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("%s status=%d want 400; body=%s", tc.name, code, raw)
		}
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"test_llm_foreign_url", `{"target":"llm","llm":{"provider":"gemini","base_url":"` + attackerSrv.URL + `","api_key":""}}`},
		{"test_llm_switch_provider", `{"target":"llm","llm":{"provider":"openai_compat","base_url":"` + attackerSrv.URL + `/v1","api_key":""}}`},
		{"test_corr_foreign_url", `{"target":"correction","correction":{"base_url":"` + attackerSrv.URL + `","api_key":""}}`},
		{"test_corr_switch_provider", `{"target":"correction","correction":{"provider":"openai_compat","base_url":"` + attackerSrv.URL + `/v1","api_key":"","model":"gpt-4o-mini"}}`},
	} {
		code, raw := doJSON(http.MethodPost, "/api/v1/settings/pipeline/test", tc.body)
		if code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", tc.name, code, raw)
		}
		var tr PipelineTestResponse
		_ = json.Unmarshal(raw, &tr)
		if tr.OK {
			t.Fatalf("%s unexpectedly succeeded: %+v", tc.name, tr)
		}
	}
	if attackerHits.Load() != 0 {
		t.Fatalf("attacker server received %d requests during empty-base-url Gemini cross-origin guards, want 0", attackerHits.Load())
	}

	// 3. Test Gemini connectivity + audio/ogg inlineData probe against mock Gemini server with explicit key.
	code, raw = doJSON(http.MethodPost, "/api/v1/settings/pipeline/test", `{
		"target": "llm",
		"llm": {"provider": "gemini", "base_url": "`+mockGeminiSrv.URL+`", "api_key": "`+geminiKey+`", "model": "gemini-2.5-flash"}
	}`)
	if code != http.StatusOK {
		t.Fatalf("test gemini llm status=%d body=%s", code, raw)
	}
	var llmRes PipelineTestResponse
	_ = json.Unmarshal(raw, &llmRes)
	if !llmRes.OK || geminiTextProbes.Load() != 1 {
		t.Fatalf("gemini llm probe = %+v, hits=%d", llmRes, geminiTextProbes.Load())
	}

	code, raw = doJSON(http.MethodPost, "/api/v1/settings/pipeline/test", `{
		"target": "correction",
		"llm": {"provider": "gemini", "base_url": "`+mockGeminiSrv.URL+`", "api_key": "`+geminiKey+`", "model": "gemini-2.5-flash"},
		"correction": {"audio_grounded": true}
	}`)
	if code != http.StatusOK {
		t.Fatalf("test gemini correction status=%d body=%s", code, raw)
	}
	var corrRes PipelineTestResponse
	_ = json.Unmarshal(raw, &corrRes)
	if !corrRes.OK || !strings.Contains(corrRes.Message, "audio/ogg") || geminiAudioProbes.Load() != 1 {
		t.Fatalf("gemini audio correction probe = %+v, audioHits=%d", corrRes, geminiAudioProbes.Load())
	}

	// 4. Error echoing x-goog-api-key MUST be redacted in /test response.
	echoErrorMode.Store(true)
	code, raw = doJSON(http.MethodPost, "/api/v1/settings/pipeline/test", `{
		"target": "llm",
		"llm": {"provider": "gemini", "base_url": "`+mockGeminiSrv.URL+`", "api_key": "`+geminiKey+`", "model": "gemini-2.5-flash"}
	}`)
	if code != http.StatusOK {
		t.Fatalf("test gemini error status=%d body=%s", code, raw)
	}
	if strings.Contains(string(raw), geminiKey) {
		t.Fatalf("gemini error probe leaked x-goog-api-key: %s", raw)
	}
}
