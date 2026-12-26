package httpapi

import (
	"bytes"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

func setupPipelineSettingsHTTPTest(
	t *testing.T,
	baseCfg config.Config,
	applyHook PipelineApplyHook,
) (*httptest.Server, *db.Store, *PipelineSettingsManager, string) {
	t.Helper()
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	mgr, err := NewPipelineSettingsManager(PipelineSettingsManagerConfig{
		Store:      store,
		BaseConfig: baseCfg,
		ApplyHook:  applyHook,
	})
	if err != nil {
		t.Fatalf("NewPipelineSettingsManager: %v", err)
	}
	if _, err := mgr.LoadInitial(ctx); err != nil {
		t.Fatalf("LoadInitial: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	const token = "settings-test-token"
	h := NewHandler(ingSvc, token, 10<<20, logger, WithPipelineSettings(mgr))
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts, store, mgr, token
}

func TestMaskSecret(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"ab", "••••"},
		{"abcd", "••••"},
		{"12345678", "••••78"},
		{"sk-live-secret-9876", "••••9876"},
	}
	for _, tc := range cases {
		if got := MaskSecret(tc.in); got != tc.want {
			t.Fatalf("MaskSecret(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPipelineSettingsAuthMaskingBlankKeyPreservationAndApplyHook(t *testing.T) {
	var commitCount atomic.Int32
	var rejectApply atomic.Bool
	var lastApplied config.Config

	baseCfg, err := config.LoadLookup(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.LoadLookup: %v", err)
	}

	ts, store, mgr, token := setupPipelineSettingsHTTPTest(t, baseCfg, func(nextCfg config.Config) (func(), error) {
		if rejectApply.Load() {
			return nil, errors.New("simulated provider build error")
		}
		return func() {
			lastApplied = nextCfg
			commitCount.Add(1)
		}, nil
	})

	// Unauthenticated requests must return 401.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/v1/settings/pipeline", ""},
		{http.MethodPut, "/api/v1/settings/pipeline", `{}`},
		{http.MethodPost, "/api/v1/settings/pipeline/test", `{"target":"local_infer"}`},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("unauth %s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s status = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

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

	// Reject enabling seed_asr without an API key.
	code, _ := doJSON(http.MethodPut, "/api/v1/settings/pipeline", `{"asr_mode":"seed_asr"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("seed_asr without key status = %d, want 400", code)
	}

	// Save Tier 1 + LLM + Tier 3 (manual audio-grounded).
	const seedSecret = "volc-super-secret-key-abcd"
	const llmSecret = "sk-llm-super-secret-wxyz"
	putBody := `{
		"asr_mode": "seed_asr",
		"seed_asr": {"api_key": "` + seedSecret + `"},
		"llm": {"base_url": "https://api.example.com/v1", "api_key": "` + llmSecret + `", "model": "gemini-2.5-flash"},
		"correction": {"enabled": true, "audio_grounded": true, "audio_mode": "manual"}
	}`
	code, raw := doJSON(http.MethodPut, "/api/v1/settings/pipeline", putBody)
	if code != http.StatusOK {
		t.Fatalf("PUT settings status = %d, want 200; body=%s", code, raw)
	}
	if strings.Contains(string(raw), seedSecret) || strings.Contains(string(raw), llmSecret) {
		t.Fatalf("PUT response leaked plaintext secret: %s", raw)
	}
	if commitCount.Load() != 1 || lastApplied.EffectiveASRProvider() != "seed_asr" || !lastApplied.CorrectionAudioGrounded {
		t.Fatalf("apply hook not committed properly: count=%d provider=%q audio=%v",
			commitCount.Load(), lastApplied.EffectiveASRProvider(), lastApplied.CorrectionAudioGrounded)
	}

	var view PipelineSettingsResponse
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal PUT response: %v", err)
	}
	if view.ASRMode != "seed_asr" || view.ASRModeSource != "db" ||
		!view.SeedASR.APIKeyConfigured || view.SeedASR.APIKeyMasked != "••••abcd" ||
		view.SeedASR.ResourceID != config.DefaultSeedASRResourceID ||
		!view.LLM.APIKeyConfigured || view.LLM.APIKeyMasked != "••••wxyz" ||
		!view.Correction.AudioGrounded || view.Correction.AudioMode != "manual" ||
		!view.Readiness.AudioGroundedReady {
		t.Fatalf("unexpected masked PUT view: %+v", view)
	}

	// Subsequent PUT leaving keys blank MUST preserve existing saved keys.
	code, raw = doJSON(http.MethodPut, "/api/v1/settings/pipeline", `{
		"asr_mode": "seed_asr",
		"seed_asr": {"api_key": "", "resource_id": "volc.seedasr.auc"},
		"llm": {"base_url": "https://api.example.com/v1", "api_key": "   ", "model": "gemini-2.5-pro"},
		"correction": {"enabled": true, "audio_grounded": true, "audio_mode": "auto"}
	}`)
	if code != http.StatusOK {
		t.Fatalf("PUT blank keys status = %d, want 200; body=%s", code, raw)
	}
	if strings.Contains(string(raw), seedSecret) || strings.Contains(string(raw), llmSecret) {
		t.Fatalf("PUT blank keys response leaked secret: %s", raw)
	}
	eff := mgr.EffectiveConfig()
	if eff.EffectiveSeedASRAPIKey() != seedSecret || eff.LLMAPIKey != llmSecret || eff.LLMModel != "gemini-2.5-pro" || eff.EffectiveCorrectionAudioMode() != "auto" {
		t.Fatalf("blank keys were not preserved cleanly: model=%q mode=%q", eff.LLMModel, eff.EffectiveCorrectionAudioMode())
	}

	// Failed applyHook must NOT mutate SQLite or live config.
	rejectApply.Store(true)
	code, _ = doJSON(http.MethodPut, "/api/v1/settings/pipeline", `{"asr_mode":"disabled"}`)
	if code != http.StatusBadRequest {
		t.Fatalf("failed applyHook status = %d, want 400", code)
	}
	savedDB, _, ok, err := store.GetRuntimePipelineSettings(t.Context())
	if err != nil || !ok || savedDB.ASRMode != "seed_asr" {
		t.Fatalf("DB should remain unchanged after failed applyHook: ok=%v err=%v mode=%q", ok, err, savedDB.ASRMode)
	}
	rejectApply.Store(false)

	// GET never exposes plaintext secrets.
	code, getRaw := doJSON(http.MethodGet, "/api/v1/settings/pipeline", "")
	if code != http.StatusOK {
		t.Fatalf("GET settings status = %d, want 200", code)
	}
	if strings.Contains(string(getRaw), seedSecret) || strings.Contains(string(getRaw), llmSecret) {
		t.Fatalf("GET response leaked plaintext secret: %s", getRaw)
	}
}

func TestPipelineSettingsEnvLockPrecedence(t *testing.T) {
	env := map[string]string{
		"HEARD_ASR_PROVIDER":              "local_infer",
		"HEARD_LOCAL_INFER_URL":           "http://100.64.0.10:8090",
		"HEARD_LLM_API_KEY":               "env-locked-llm-key-9999",
		"HEARD_LLM_BASE_URL":              "https://env.example.com/v1",
		"HEARD_LLM_MODEL":                 "gpt-4o-mini",
		"HEARD_CORRECTION_AUDIO_GROUNDED": "true",
		"HEARD_CORRECTION_AUDIO_MODE":     "manual",
	}
	baseCfg, err := config.LoadLookup(nil, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("config.LoadLookup: %v", err)
	}

	ts, store, mgr, token := setupPipelineSettingsHTTPTest(t, baseCfg, nil)

	// Even if SQLite already contains conflicting DB overrides from an earlier run,
	// env_locked MUST win on LoadInitial and GET.
	if _, err := store.SaveRuntimePipelineSettings(t.Context(), db.RuntimePipelineSettings{
		ASRMode: "seed_asr",
		LocalInfer: db.RuntimeLocalInferSettings{
			URL: "http://127.0.0.1:9999",
		},
		LLM: db.RuntimeLLMSettings{
			APIKey: "db-overridden-key-0000",
		},
		ExplicitSet: map[string]bool{
			"asr_mode":        true,
			"local_infer.url": true,
			"llm.api_key":     true,
		},
	}, mgr.now()); err != nil {
		t.Fatalf("seed conflicting db settings: %v", err)
	}
	loadedEff, err := mgr.LoadInitial(t.Context())
	if err != nil {
		t.Fatalf("LoadInitial: %v", err)
	}
	if loadedEff.EffectiveASRProvider() != "local_infer" ||
		loadedEff.NormalizedLocalInferURL() != "http://100.64.0.10:8090" ||
		loadedEff.LLMAPIKey != "env-locked-llm-key-9999" {
		t.Fatalf("env_locked did not override DB: provider=%q url=%q", loadedEff.EffectiveASRProvider(), loadedEff.LocalInferURL)
	}

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	resp, err := client.Get(ts.URL + "/api/v1/settings/pipeline")
	if err != nil {
		t.Fatalf("GET settings: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(raw), "env-locked-llm-key-9999") {
		t.Fatalf("GET leaked env_locked secret: %s", raw)
	}
	var view PipelineSettingsResponse
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	if view.ASRModeSource != "env_locked" || view.LocalInfer.URLSource != "env_locked" ||
		view.LLM.APIKeySource != "env_locked" || view.LLM.APIKeyMasked != "••••9999" ||
		view.Correction.AudioGroundedSource != "env_locked" {
		t.Fatalf("expected env_locked source flags, got %+v", view)
	}

	// Attempting to overwrite an env_locked field via PUT returns 400.
	putReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline", strings.NewReader(`{"asr_mode":"disabled"}`))
	putReq.Header.Set("Content-Type", "application/json")
	putResp, err := client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT locked field: %v", err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT locked asr_mode status = %d, want 400", putResp.StatusCode)
	}

	// Submitting unlocked fields while omitting locked fields succeeds.
	okReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline", strings.NewReader(`{"seed_asr":{"resource_id":"volc.seedasr.auc"}}`))
	okReq.Header.Set("Content-Type", "application/json")
	okResp, err := client.Do(okReq)
	if err != nil {
		t.Fatalf("PUT unlocked field: %v", err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT unlocked field status = %d, want 200", okResp.StatusCode)
	}
}

func TestPipelineSettingsConnectivityDiagnostics(t *testing.T) {
	// Fake local-infer node.
	liSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"Metal","asr_backend":"VibeVoice-ASR + ForcedAligner","models_loaded":true,"voiceprint_model_id":"wespeaker-cnceleb-resnet34-lm-v1","voiceprint_dim":256}`))
	}))
	t.Cleanup(liSrv.Close)

	// Fake Seed-ASR server verifying ONLY /query is called (never /submit!).
	var seedSubmitHits atomic.Int32
	seedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/submit") {
			seedSubmitHits.Add(1)
			http.Error(w, "submit must not be called by probe", http.StatusInternalServerError)
			return
		}
		key := r.Header.Get("X-Api-Key")
		resID := r.Header.Get("X-Api-Resource-Id")
		switch {
		case key == "good-seed-key-1234" && resID == "volc.seedasr.auc":
			w.Header().Set("X-Api-Status-Code", "45000001")
			w.Header().Set("X-Api-Message", "task not found")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		case key == "no-quota-key-1234":
			w.Header().Set("X-Api-Status-Code", "45000030")
			w.Header().Set("X-Api-Message", "resource not authorized")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.Header().Set("X-Api-Status-Code", "45000010")
			w.Header().Set("X-Api-Message", "invalid key "+key)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(seedSrv.Close)

	// Fake OpenAI-compatible multimodal LLM server.
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer good-llm-key-5678" {
			http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
			return
		}
		hasAudio := bytes.Contains(body, []byte(`"input_audio"`))
		if bytes.Contains(body, []byte(`"text-only-model"`)) && hasAudio {
			http.Error(w, `{"error":{"message":"model does not support input_audio"}}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	t.Cleanup(llmSrv.Close)

	baseCfg, err := config.LoadLookup(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.LoadLookup: %v", err)
	}
	ts, _, _, token := setupPipelineSettingsHTTPTest(t, baseCfg, nil)
	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	postTest := func(body string) PipelineTestResponse {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/api/v1/settings/pipeline/test", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST test: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST test status = %d, want 200; body=%s", resp.StatusCode, raw)
		}
		var out PipelineTestResponse
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal test resp: %v", err)
		}
		return out
	}

	// 1. local_infer online test
	liRes := postTest(`{"target":"local_infer","local_infer":{"url":"` + liSrv.URL + `"}}`)
	if !liRes.OK || !strings.Contains(liRes.Message, "VibeVoice-ASR") {
		t.Fatalf("local_infer test = %+v", liRes)
	}

	// 2. seed_asr auth valid (zero /submit calls!)
	seedOK := postTest(`{"target":"seed_asr","seed_asr":{"api_key":"good-seed-key-1234","base_url":"` + seedSrv.URL + `","resource_id":"volc.seedasr.auc"}}`)
	if !seedOK.OK || seedSubmitHits.Load() != 0 {
		t.Fatalf("seed_asr ok test = %+v, submitHits=%d", seedOK, seedSubmitHits.Load())
	}

	// 3. seed_asr 401 unauthorized (must NOT echo bad key!)
	seed401 := postTest(`{"target":"seed_asr","seed_asr":{"api_key":"bad-secret-xyz","base_url":"` + seedSrv.URL + `"}}`)
	if seed401.OK || !strings.Contains(seed401.Message, "401") || strings.Contains(seed401.Message, "bad-secret-xyz") {
		t.Fatalf("seed_asr 401 test = %+v", seed401)
	}

	// 4. seed_asr 403 entitlement error
	seed403 := postTest(`{"target":"seed_asr","seed_asr":{"api_key":"no-quota-key-1234","base_url":"` + seedSrv.URL + `"}}`)
	if seed403.OK || !strings.Contains(seed403.Message, "403") {
		t.Fatalf("seed_asr 403 test = %+v", seed403)
	}

	// 5. Save good keys, then test multimodal correction with blank key (inherits saved key!).
	saveReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline", strings.NewReader(`{
		"llm": {"base_url": "`+llmSrv.URL+`", "api_key": "good-llm-key-5678", "model": "gemini-2.5-flash"},
		"correction": {"enabled": true, "audio_grounded": true, "audio_mode": "manual"}
	}`))
	saveReq.Header.Set("Content-Type", "application/json")
	saveResp, err := client.Do(saveReq)
	if err != nil || saveResp.StatusCode != http.StatusOK {
		t.Fatalf("save llm settings failed: err=%v resp=%v", err, saveResp)
	}
	_ = saveResp.Body.Close()

	corrOK := postTest(`{"target":"correction"}`)
	if !corrOK.OK || !strings.Contains(corrOK.Message, "input_audio") {
		t.Fatalf("multimodal correction test = %+v", corrOK)
	}

	// 6. Text-only model override with audio_grounded=true should diagnose unsupported input_audio.
	corrUnsupported := postTest(`{"target":"correction","correction":{"audio_grounded":true,"model":"text-only-model"}}`)
	if corrUnsupported.OK || !strings.Contains(corrUnsupported.Message, "input_audio") {
		t.Fatalf("unsupported multimodal correction test = %+v", corrUnsupported)
	}
}
