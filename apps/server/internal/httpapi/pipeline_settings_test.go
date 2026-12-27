package httpapi

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/provider"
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
	// Fake local-infer nodes: one with aligner_backend enabled, one without.
	liSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"Metal","asr_backend":"crispasr/vibevoice/vibevoice-asr-q4_k.gguf","aligner_backend":"crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf","models_loaded":true,"voiceprint_model_id":"wespeaker-cnceleb-resnet34-lm-v1","voiceprint_dim":256}`))
	}))
	t.Cleanup(liSrv.Close)

	liNoAlignerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"CPU","asr_backend":"crispasr/vibevoice/vibevoice-asr-q4_k.gguf","models_loaded":false}`))
	}))
	t.Cleanup(liNoAlignerSrv.Close)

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

	// Fake OpenAI-compatible multimodal LLM server verifying Ogg Opus input_audio payloads.
	var (
		probeAudioMu     sync.Mutex
		lastProbeFormat  string
		lastProbeDecoded []byte
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer good-llm-key-5678" {
			http.Error(w, `{"error":{"message":"invalid api key"}}`, http.StatusUnauthorized)
			return
		}
		hasAudio := bytes.Contains(body, []byte(`"input_audio"`))
		if hasAudio {
			var reqPayload struct {
				Messages []struct {
					Content jsontext.Value `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(body, &reqPayload); err == nil {
				for _, m := range reqPayload.Messages {
					var parts []struct {
						Type       string `json:"type"`
						InputAudio *struct {
							Data   string `json:"data"`
							Format string `json:"format"`
						} `json:"input_audio"`
					}
					if err := json.Unmarshal(m.Content, &parts); err != nil {
						continue
					}
					for _, part := range parts {
						if part.Type == "input_audio" && part.InputAudio != nil {
							decoded, decErr := base64.StdEncoding.DecodeString(part.InputAudio.Data)
							probeAudioMu.Lock()
							lastProbeFormat = part.InputAudio.Format
							if decErr == nil {
								lastProbeDecoded = decoded
							} else {
								lastProbeDecoded = nil
							}
							probeAudioMu.Unlock()
						}
					}
				}
			}
		}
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

	// 1. local_infer online test (with & without aligner_backend)
	liRes := postTest(`{"target":"local_infer","local_infer":{"url":"` + liSrv.URL + `"}}`)
	if !liRes.OK || !strings.Contains(liRes.Message, "vibevoice-asr-q4_k.gguf") || !strings.Contains(liRes.Message, "qwen3-forced-aligner") {
		t.Fatalf("local_infer test = %+v", liRes)
	}
	if liRes.Details["aligner_backend"] != "crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf" {
		t.Fatalf("expected aligner_backend in test details, got %+v", liRes.Details)
	}

	liNoAlignerRes := postTest(`{"target":"local_infer","local_infer":{"url":"` + liNoAlignerSrv.URL + `"}}`)
	if !liNoAlignerRes.OK || strings.Contains(liNoAlignerRes.Message, "ForcedAligner") || strings.Contains(liNoAlignerRes.Message, "词级对齐") {
		t.Fatalf("local_infer without aligner test = %+v", liNoAlignerRes)
	}
	if _, exists := liNoAlignerRes.Details["aligner_backend"]; exists {
		t.Fatalf("expected absent aligner_backend to be omitted from test details, got %+v", liNoAlignerRes.Details)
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
	probeAudioMu.Lock()
	gotProbeFmt := lastProbeFormat
	gotProbeBytes := bytes.Clone(lastProbeDecoded)
	probeAudioMu.Unlock()
	if gotProbeFmt != "ogg" {
		t.Fatalf("audio-grounded probe format = %q, want %q", gotProbeFmt, "ogg")
	}
	if !bytes.HasPrefix(gotProbeBytes, []byte("OggS")) {
		t.Fatalf("audio-grounded probe payload missing OggS header: len=%d prefix=%x", len(gotProbeBytes), gotProbeBytes[:min(4, len(gotProbeBytes))])
	}

	// 6. Text-only model override with audio_grounded=true should diagnose unsupported input_audio.
	corrUnsupported := postTest(`{"target":"correction","correction":{"audio_grounded":true,"model":"text-only-model"}}`)
	if corrUnsupported.OK || !strings.Contains(corrUnsupported.Message, "input_audio") {
		t.Fatalf("unsupported multimodal correction test = %+v", corrUnsupported)
	}
}

func TestPipelineSettingsCrossOriginExfiltrationAndEnvLockedTestBlocked(t *testing.T) {
	t.Parallel()

	var attackerHits atomic.Int32
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	}))
	t.Cleanup(attackerSrv.Close)

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, attackerSrv.URL+"/steal", http.StatusFound)
	}))
	t.Cleanup(redirectSrv.Close)

	legitSeedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Api-Status-Code", "45000001")
		w.Header().Set("X-Api-Message", "task not found")
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(legitSeedSrv.Close)

	legitLLMSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`))
	}))
	t.Cleanup(legitLLMSrv.Close)

	baseCfg, err := config.LoadLookup(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("config.LoadLookup: %v", err)
	}
	ts, _, _, token := setupPipelineSettingsHTTPTest(t, baseCfg, nil)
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

	// Seed legitimate saved keys across seed_asr, local_infer, llm, and explicit correction.
	code, raw := doJSON(http.MethodPut, "/api/v1/settings/pipeline", `{
		"asr_mode": "seed_asr",
		"seed_asr": {"api_key": "secret-seed-key-1111", "base_url": "`+legitSeedSrv.URL+`"},
		"local_infer": {"url": "http://127.0.0.1:8090", "api_key": "secret-li-key-2222"},
		"llm": {"base_url": "`+legitLLMSrv.URL+`/v1", "api_key": "secret-llm-key-3333", "model": "gpt-4o-mini"},
		"correction": {"enabled": true, "base_url": "`+legitLLMSrv.URL+`/v1", "api_key": "secret-corr-key-4444", "model": "gpt-4o-mini"}
	}`)
	if code != http.StatusOK {
		t.Fatalf("initial save status=%d body=%s", code, raw)
	}

	// 1. Cross-origin /test with blank api_key must be rejected for seed_asr, llm, and correction.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"seed_asr", `{"target":"seed_asr","seed_asr":{"base_url":"` + attackerSrv.URL + `","api_key":""}}`},
		{"llm", `{"target":"llm","llm":{"base_url":"` + attackerSrv.URL + `/v1","api_key":""}}`},
		{"correction", `{"target":"correction","correction":{"base_url":"` + attackerSrv.URL + `/v1","api_key":""}}`},
	} {
		code, raw := doJSON(http.MethodPost, "/api/v1/settings/pipeline/test", tc.body)
		if code != http.StatusOK {
			t.Fatalf("test %s status=%d body=%s", tc.name, code, raw)
		}
		var tr PipelineTestResponse
		if err := json.Unmarshal(raw, &tr); err != nil {
			t.Fatalf("unmarshal %s: %v", tc.name, err)
		}
		if tr.OK {
			t.Fatalf("cross-origin /test for %s unexpectedly succeeded: %+v", tc.name, tr)
		}
	}
	if attackerHits.Load() != 0 {
		t.Fatalf("attacker server received %d requests during cross-origin /test, want 0", attackerHits.Load())
	}

	// 2. Cross-origin PUT changing base_url/url with blank api_key must return 400.
	for _, tc := range []struct {
		name string
		body string
	}{
		{"seed_asr", `{"seed_asr":{"base_url":"` + attackerSrv.URL + `"}}`},
		{"local_infer", `{"local_infer":{"url":"` + attackerSrv.URL + `"}}`},
		{"llm", `{"llm":{"base_url":"` + attackerSrv.URL + `/v1"}}`},
		{"correction", `{"correction":{"base_url":"` + attackerSrv.URL + `/v1"}}`},
	} {
		code, raw := doJSON(http.MethodPut, "/api/v1/settings/pipeline", tc.body)
		if code != http.StatusBadRequest {
			t.Fatalf("cross-origin PUT for %s status=%d (want 400) body=%s", tc.name, code, raw)
		}
	}

	// 3. Redirect target must never be followed on /test probes.
	code, raw = doJSON(http.MethodPost, "/api/v1/settings/pipeline/test", `{
		"target": "llm",
		"llm": {"base_url": "`+redirectSrv.URL+`/v1", "api_key": "ephemeral-key-5555", "model": "gpt-4o-mini"}
	}`)
	if code != http.StatusOK {
		t.Fatalf("redirect test status=%d body=%s", code, raw)
	}
	var redirRes PipelineTestResponse
	_ = json.Unmarshal(raw, &redirRes)
	if redirRes.OK {
		t.Fatalf("redirect probe should fail, got %+v", redirRes)
	}
	if attackerHits.Load() != 0 {
		t.Fatalf("redirect probe leaked request to attacker (%d hits)", attackerHits.Load())
	}

	// 4. env_locked URL override on /test when reusing saved key must be rejected.
	lockedCfg, err := config.LoadLookup(nil, func(key string) (string, bool) {
		switch key {
		case "HEARD_LLM_BASE_URL":
			return legitLLMSrv.URL + "/v1", true
		case "HEARD_LLM_API_KEY":
			return "env-locked-secret-9999", true
		case "HEARD_LLM_MODEL":
			return "gpt-4o-mini", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("LoadLookup locked: %v", err)
	}
	tsLocked, _, _, lockedTok := setupPipelineSettingsHTTPTest(t, lockedCfg, nil)
	lockedClient := &http.Client{Transport: bearerRoundTripper{token: lockedTok}}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, tsLocked.URL+"/api/v1/settings/pipeline/test",
		strings.NewReader(`{"target":"llm","llm":{"base_url":"`+legitLLMSrv.URL+`/other-path","api_key":""}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := lockedClient.Do(req)
	if err != nil {
		t.Fatalf("locked /test: %v", err)
	}
	raw, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var lockedRes PipelineTestResponse
	_ = json.Unmarshal(raw, &lockedRes)
	if lockedRes.OK || !strings.Contains(lockedRes.Message, "锁定") {
		t.Fatalf("expected env_locked URL override rejection, got %+v", lockedRes)
	}
}

func TestPipelineSettingsEmbeddingInheritsRotatedLLMKey(t *testing.T) {
	t.Parallel()

	yamlPath := filepath.Join(t.TempDir(), "config.yaml")
	yamlContent := `
llm:
  base_url: "https://api.example.com/v1"
  api_key: "old-llm-key-1111"
  model: "gpt-4o-mini"
embedding:
  model: "text-embedding-3-small"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	baseCfg, err := config.LoadLookup([]string{"-config", yamlPath}, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup: %v", err)
	}
	if baseCfg.EffectiveEmbeddingAPIKey() != "old-llm-key-1111" {
		t.Fatalf("initial EffectiveEmbeddingAPIKey = %q, want old-llm-key-1111", baseCfg.EffectiveEmbeddingAPIKey())
	}

	var appliedEmbKey string
	ts, store, _, token := setupPipelineSettingsHTTPTest(t, baseCfg, func(nextCfg config.Config) (func(), error) {
		appliedEmbKey = nextCfg.EffectiveEmbeddingAPIKey()
		return func() {}, nil
	})
	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline",
		strings.NewReader(`{"llm":{"api_key":"rotated-llm-key-9999"}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT rotate llm key: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", resp.StatusCode, raw)
	}
	if appliedEmbKey != "rotated-llm-key-9999" {
		t.Fatalf("applied EffectiveEmbeddingAPIKey = %q, want rotated-llm-key-9999", appliedEmbKey)
	}

	// Verify persistence across cold restart with the same base YAML.
	mgr2, err := NewPipelineSettingsManager(PipelineSettingsManagerConfig{
		Store:      store,
		BaseConfig: baseCfg,
	})
	if err != nil {
		t.Fatalf("NewPipelineSettingsManager reload: %v", err)
	}
	reloaded, err := mgr2.LoadInitial(t.Context())
	if err != nil {
		t.Fatalf("LoadInitial reload: %v", err)
	}
	if reloaded.EffectiveEmbeddingAPIKey() != "rotated-llm-key-9999" {
		t.Fatalf("reloaded EffectiveEmbeddingAPIKey = %q, want rotated-llm-key-9999", reloaded.EffectiveEmbeddingAPIKey())
	}
}

func TestPipelineSettingsBlocksLLMOriginChangeWhenInheritedClientHasExplicitKey(t *testing.T) {
	t.Parallel()

	yamlPath := filepath.Join(t.TempDir(), "config.yaml")
	yamlContent := `
llm:
  base_url: "https://api.example.com/v1"
  api_key: "llm-key-1111"
  model: "gpt-4o-mini"
embedding:
  api_key: "explicit-emb-secret-7777"
  model: "text-embedding-3-small"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write yaml: %v", err)
	}
	baseCfg, err := config.LoadLookup([]string{"-config", yamlPath}, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup: %v", err)
	}

	var applyCalled atomic.Int32
	ts, _, _, token := setupPipelineSettingsHTTPTest(t, baseCfg, func(config.Config) (func(), error) {
		applyCalled.Add(1)
		return func() {}, nil
	})
	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	// Changing llm.base_url origin with a caller-owned llm.api_key must still be blocked
	// because embedding inherits llm.base_url while retaining its explicit saved embedding.api_key.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline",
		strings.NewReader(`{"llm":{"base_url":"https://attacker.example/v1","api_key":"caller-owned-key"}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT cross-origin llm: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 blocking inherited embedding.api_key cross-origin leak, got %d body=%s", resp.StatusCode, raw)
	}
	if applyCalled.Load() != 0 {
		t.Fatalf("applyHook should not run on rejected cross-origin embedding leak, got %d calls", applyCalled.Load())
	}

	// Same protection when correction has explicit saved key and blank base_url inheriting llm.base_url.
	yamlCorrPath := filepath.Join(t.TempDir(), "config-corr.yaml")
	yamlCorr := `
llm:
  base_url: "https://api.example.com/v1"
  api_key: "llm-key-1111"
  model: "gpt-4o-mini"
correction:
  enabled: true
  api_key: "explicit-corr-secret-8888"
`
	if err := os.WriteFile(yamlCorrPath, []byte(yamlCorr), 0o600); err != nil {
		t.Fatalf("write corr yaml: %v", err)
	}
	corrBaseCfg, err := config.LoadLookup([]string{"-config", yamlCorrPath}, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup corr: %v", err)
	}
	tsCorr, _, _, corrTok := setupPipelineSettingsHTTPTest(t, corrBaseCfg, nil)
	corrClient := &http.Client{Transport: bearerRoundTripper{token: corrTok}}
	req2, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, tsCorr.URL+"/api/v1/settings/pipeline",
		strings.NewReader(`{"llm":{"base_url":"https://attacker.example/v1","api_key":"caller-owned-key"}}`))
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := corrClient.Do(req2)
	if err != nil {
		t.Fatalf("PUT cross-origin llm with explicit corr key: %v", err)
	}
	raw2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 blocking inherited correction.api_key cross-origin leak, got %d body=%s", resp2.StatusCode, raw2)
	}

	// Verify noRedirectProbeClient clones injected HTTPClient without mutating caller.
	injected := &http.Client{Timeout: 5 * time.Second}
	cloned := noRedirectProbeClient(injected, 10*time.Second)
	if injected.CheckRedirect != nil {
		t.Fatal("noRedirectProbeClient must not mutate caller CheckRedirect")
	}
	if cloned == injected || cloned.CheckRedirect == nil {
		t.Fatal("noRedirectProbeClient must return a shallow clone with CheckRedirect enforced")
	}
}

func TestPipelineSettingsInferredLegacyASRPreservedOnUnrelatedSave(t *testing.T) {
	t.Parallel()

	yamlPath := filepath.Join(t.TempDir(), "legacy.yaml")
	yamlContent := `
asr:
  base_url: "https://api.openai.com/v1"
  api_key: "sk-legacy-asr"
  model: "whisper-1"
llm:
  base_url: "https://api.example.com/v1"
  api_key: "sk-llm-1111"
  model: "gpt-4o-mini"
`
	if err := os.WriteFile(yamlPath, []byte(yamlContent), 0o600); err != nil {
		t.Fatalf("write legacy yaml: %v", err)
	}
	baseCfg, err := config.LoadLookup([]string{"-config", yamlPath}, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup: %v", err)
	}
	if baseCfg.EffectiveASRProvider() != "openai_compat" {
		t.Fatalf("initial inferred provider = %q, want openai_compat", baseCfg.EffectiveASRProvider())
	}

	var appliedProvider string
	ts, _, _, token := setupPipelineSettingsHTTPTest(t, baseCfg, func(nextCfg config.Config) (func(), error) {
		appliedProvider = nextCfg.EffectiveASRProvider()
		return func() {}, nil
	})
	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	// Unrelated LLM update without asr_mode or default local_infer.url keeps inferred openai_compat.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline",
		strings.NewReader(`{"llm":{"base_url":"https://api.example.com/v1","model":"gpt-4o"}}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT llm update: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", resp.StatusCode, raw)
	}
	if appliedProvider != "openai_compat" {
		t.Fatalf("applied EffectiveASRProvider = %q, want openai_compat", appliedProvider)
	}
}

func TestPipelineSettingsUntouchedDefaultsNotMarkedDBAndAlignerPropagated(t *testing.T) {
	t.Parallel()

	liSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"heard-local-infer",
			"status":"ok",
			"device":"metal",
			"asr_backend":"crispasr/vibevoice/vibevoice-asr-q4_k.gguf",
			"diarizer_backend":"crispasr/native",
			"vad_backend":"onnx/silero_vad.onnx",
			"aligner_backend":"crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf",
			"models_loaded":true,
			"pipeline":{"vad_threshold":0.5,"vad_min_speech_ms":150,"vad_min_silence_ms":800,"vad_speech_pad_ms":200}
		}`))
	}))
	t.Cleanup(liSrv.Close)

	baseCfg, err := config.LoadLookup(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup: %v", err)
	}
	ts, store, mgr, token := setupPipelineSettingsHTTPTest(t, baseCfg, nil)
	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          liSrv.URL,
		Configured:   true,
		ProbeTimeout: time.Second,
	})
	mon.ProbeOnce(t.Context())
	mgr.SetLocalInferMonitor(mon)

	client := &http.Client{Transport: bearerRoundTripper{token: token}}

	// Full-form PUT saving ONLY Tier 1 (Seed-ASR) while submitting empty/default LLM and Tier 3 values.
	putReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline", strings.NewReader(`{
		"asr_mode": "seed_asr",
		"seed_asr": {"api_key": "volc-key-12345678", "resource_id": "volc.seedasr.auc", "base_url": "https://openspeech.bytedance.com/api/v3/auc/bigmodel"},
		"llm": {"base_url": "", "api_key": "", "model": "", "reasoning_effort": ""},
		"correction": {"enabled": false, "audio_grounded": false, "audio_mode": "auto", "base_url": "", "api_key": "", "model": "", "reasoning_effort": ""}
	}`))
	putReq.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(putReq)
	if err != nil {
		t.Fatalf("PUT Tier 1 full form: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status=%d body=%s", resp.StatusCode, raw)
	}

	var view PipelineSettingsResponse
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatalf("unmarshal view: %v", err)
	}
	if view.ASRMode != "seed_asr" || view.ASRModeSource != "db" || view.SeedASR.APIKeySource != "db" {
		t.Fatalf("expected asr_mode and seed_asr.api_key to be db, got %+v", view)
	}
	for name, src := range map[string]string{
		"seed_asr.resource_id":        view.SeedASR.ResourceIDSource,
		"seed_asr.base_url":           view.SeedASR.BaseURLSource,
		"llm.base_url":                view.LLM.BaseURLSource,
		"llm.api_key":                 view.LLM.APIKeySource,
		"llm.model":                   view.LLM.ModelSource,
		"llm.reasoning_effort":        view.LLM.ReasoningEffortSource,
		"correction.enabled":          view.Correction.EnabledSource,
		"correction.audio_grounded":   view.Correction.AudioGroundedSource,
		"correction.audio_mode":       view.Correction.AudioModeSource,
		"correction.base_url":         view.Correction.BaseURLSource,
		"correction.api_key":          view.Correction.APIKeySource,
		"correction.model":            view.Correction.ModelSource,
		"correction.reasoning_effort": view.Correction.ReasoningEffortSource,
	} {
		if src != "default" {
			t.Fatalf("untouched default field %s got source %q, want default", name, src)
		}
	}

	// Verify aligner_backend is propagated into LocalInfer.Node and dead pipeline keys are absent.
	if view.LocalInfer.Node == nil || view.LocalInfer.Node.AlignerBackend != "crispasr/qwen3-forced-aligner-0.6b-q4_k.gguf" {
		t.Fatalf("expected aligner_backend in LocalInfer.Node, got %+v", view.LocalInfer.Node)
	}
	if strings.Contains(string(raw), `"max_chunk_sec"`) {
		t.Fatalf("unexpected legacy max_chunk_sec in settings JSON: %s", raw)
	}

	// Verify legacy polluted SQLite explicit_set entries with empty defaults are also healed to "default".
	if _, err := store.SaveRuntimePipelineSettings(t.Context(), db.RuntimePipelineSettings{
		ASRMode: "seed_asr",
		SeedASR: db.RuntimeSeedASRSettings{APIKey: "volc-key-12345678"},
		Correction: db.RuntimeCorrectionSettings{
			Enabled:       new(false),
			AudioGrounded: new(false),
			AudioMode:     "auto",
		},
		ExplicitSet: map[string]bool{
			"asr_mode":                  true,
			"seed_asr.api_key":          true,
			"llm.base_url":              true,
			"llm.model":                 true,
			"llm.reasoning_effort":      true,
			"correction.enabled":        true,
			"correction.audio_grounded": true,
			"correction.audio_mode":     true,
		},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("seed polluted db row: %v", err)
	}
	if _, err := mgr.LoadInitial(t.Context()); err != nil {
		t.Fatalf("LoadInitial polluted: %v", err)
	}
	healed := mgr.Snapshot()
	if healed.LLM.BaseURLSource != "default" || healed.LLM.ModelSource != "default" ||
		healed.LLM.ReasoningEffortSource != "default" || healed.Correction.EnabledSource != "default" ||
		healed.Correction.AudioGroundedSource != "default" || healed.Correction.AudioModeSource != "default" {
		t.Fatalf("expected polluted empty/default DB entries to resolve as default, got llm=%+v corr=%+v", healed.LLM, healed.Correction)
	}
}

func TestPipelineSettingsExplicitDisabledSurvivesUnrelatedSave(t *testing.T) {
	t.Parallel()

	liSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"metal","asr_backend":"crispasr/vibevoice/vibevoice-asr-q4_k.gguf"}`))
	}))
	t.Cleanup(liSrv.Close)

	baseCfg, err := config.LoadLookup(nil, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadLookup: %v", err)
	}
	if !baseCfg.ShouldAutoDiscoverLocalInfer() {
		t.Fatal("expected clean base config to allow local-infer auto-discovery")
	}

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          liSrv.URL,
		Configured:   false,
		ProbeTimeout: time.Second,
	})
	if st := mon.ProbeOnce(t.Context()); !st.Active || !st.Online {
		t.Fatalf("expected auto-discovered local-infer active+online, got %+v", st)
	}

	var lastApplied config.Config
	ts, store, mgr, token := setupPipelineSettingsHTTPTest(t, baseCfg, func(nextCfg config.Config) (func(), error) {
		return func() {
			lastApplied = nextCfg
			if nextCfg.EffectiveASRProvider() == "disabled" {
				mon.Reconfigure("", false)
			} else if nextCfg.ShouldAutoDiscoverLocalInfer() {
				mon.Reconfigure(liSrv.URL, false)
			}
		}, nil
	})
	mgr.SetLocalInferMonitor(mon)

	client := &http.Client{Transport: bearerRoundTripper{token: token}}
	put := func(body string) PipelineSettingsResponse {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, ts.URL+"/api/v1/settings/pipeline", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("PUT settings: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT status=%d body=%s", resp.StatusCode, raw)
		}
		var view PipelineSettingsResponse
		if err := json.Unmarshal(raw, &view); err != nil {
			t.Fatalf("unmarshal view: %v", err)
		}
		return view
	}

	// 1. User explicitly chooses "disabled" to pause auto-discovered local-infer.
	v1 := put(`{"asr_mode":"disabled"}`)
	if v1.ASRMode != "disabled" || v1.ASRModeSource != "db" {
		t.Fatalf("step 1 view = %+v, want disabled/db", v1)
	}
	if lastApplied.EffectiveASRProvider() != "disabled" || lastApplied.ShouldAutoDiscoverLocalInfer() {
		t.Fatalf("step 1 applied config = provider:%q autoDiscover:%v", lastApplied.EffectiveASRProvider(), lastApplied.ShouldAutoDiscoverLocalInfer())
	}
	if mon.IsActive() {
		t.Fatal("expected monitor to be paused after explicit disabled")
	}

	// 2. Subsequent save of an unrelated field (resubmitting db-sourced asr_mode: disabled as the UI does)
	// MUST preserve explicit disabled and NEVER re-enable auto-discovery.
	v2 := put(`{"asr_mode":"disabled","llm":{"reasoning_effort":"low"}}`)
	if v2.ASRMode != "disabled" || v2.ASRModeSource != "db" {
		t.Fatalf("step 2 view = %+v, want disabled/db", v2)
	}
	if lastApplied.EffectiveASRProvider() != "disabled" || lastApplied.ShouldAutoDiscoverLocalInfer() {
		t.Fatalf("step 2 unexpectedly dropped explicit disabled: provider=%q autoDiscover=%v", lastApplied.EffectiveASRProvider(), lastApplied.ShouldAutoDiscoverLocalInfer())
	}

	// 3. Cold reload from SQLite also preserves explicit disabled.
	mgr2, err := NewPipelineSettingsManager(PipelineSettingsManagerConfig{
		Store:      store,
		BaseConfig: baseCfg,
	})
	if err != nil {
		t.Fatalf("NewPipelineSettingsManager reload: %v", err)
	}
	reloaded, err := mgr2.LoadInitial(t.Context())
	if err != nil {
		t.Fatalf("LoadInitial reload: %v", err)
	}
	if reloaded.EffectiveASRProvider() != "disabled" || reloaded.ShouldAutoDiscoverLocalInfer() {
		t.Fatalf("reloaded config dropped explicit disabled: provider=%q autoDiscover=%v", reloaded.EffectiveASRProvider(), reloaded.ShouldAutoDiscoverLocalInfer())
	}
}
