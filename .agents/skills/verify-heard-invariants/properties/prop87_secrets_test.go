package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
)

const secretAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_+/="

func randSecret(rng *rand.Rand, prefix string) string {
	n := 16 + rng.IntN(24)
	var b strings.Builder
	b.WriteString(prefix)
	for range n {
		b.WriteByte(secretAlphabet[rng.IntN(len(secretAlphabet))])
	}
	return b.String()
}

// Property 87: Secret non-leakage across GET /api/v1/settings/pipeline, POST /test
// (even under adversarial upstream error echoing), cross-origin exfiltration guard,
// and PR #98/#99 Ogg Opus input_audio probe verification.
func TestProp87SecretNonLeakageAndOggProbe(t *testing.T) {
	rng := rand.New(rand.NewPCG(8701, 2026))

	var leakAttempts atomic.Int64
	var oggAudioProbes atomic.Int64
	var nonOggAudioProbes atomic.Int64
	echoStatus := []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError, http.StatusBadGateway}
	var currentStatus atomic.Int32
	currentStatus.Store(http.StatusBadRequest)

	advUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakAttempts.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)

		// Inspect any input_audio probe payload to assert PR #98/#99 Ogg Opus contract.
		if len(bodyBytes) > 0 && strings.Contains(string(bodyBytes), `"input_audio"`) {
			var req struct {
				Messages []struct {
					Content any `json:"content"`
				} `json:"messages"`
			}
			if err := json.Unmarshal(bodyBytes, &req); err == nil {
				for _, m := range req.Messages {
					parts, ok := m.Content.([]any)
					if !ok {
						continue
					}
					for _, rawPart := range parts {
						part, ok := rawPart.(map[string]any)
						if !ok || part["type"] != "input_audio" {
							continue
						}
						ia, _ := part["input_audio"].(map[string]any)
						format, _ := ia["format"].(string)
						dataB64, _ := ia["data"].(string)
						decoded, decErr := base64.StdEncoding.DecodeString(dataB64)
						if format == "ogg" && decErr == nil && len(decoded) >= 4 && string(decoded[:4]) == "OggS" {
							oggAudioProbes.Add(1)
						} else {
							nonOggAudioProbes.Add(1)
						}
					}
				}
			}
		}

		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		xKey := r.Header.Get("X-Api-Key")
		echoed := auth
		if echoed == "" {
			echoed = xKey
		}
		st := int(currentStatus.Load())
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/query" {
			w.Header().Set("X-Api-Status-Code", "50000099")
			w.Header().Set("X-Api-Message", fmt.Sprintf("invalid token %s for seed_asr", echoed))
		}
		w.WriteHeader(st)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"unsupported input_audio for key %s","type":"invalid_request_error"}}`, echoed)
	}))
	defer advUpstream.Close()

	var attackerHits atomic.Int64
	attackerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attackerHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("pwned"))
	}))
	defer attackerSrv.Close()

	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer store.Close()

	for trial := range 100 {
		seedKey := randSecret(rng, "seed-")
		liKey := randSecret(rng, "li-")
		llmKey := randSecret(rng, "llm-")
		corrKey := randSecret(rng, "corr-")
		allSecrets := []string{seedKey, liKey, llmKey, corrKey}

		baseCfg := config.Config{
			ASRProvider:             "seed_asr",
			ASRSeedAPIKey:           seedKey,
			ASRSeedBaseURL:          advUpstream.URL,
			LocalInferURL:           advUpstream.URL,
			LocalInferAPIKey:        liKey,
			LLMBaseURL:              advUpstream.URL,
			LLMAPIKey:               llmKey,
			LLMModel:                "gpt-test",
			RawCorrectionBaseURL:    advUpstream.URL,
			RawCorrectionAPIKey:     corrKey,
			RawCorrectionModel:      "gpt-corr-test",
			CorrectionBaseURL:       advUpstream.URL,
			CorrectionAPIKey:        corrKey,
			CorrectionModel:         "gpt-corr-test",
			CorrectionAudioGrounded: trial%2 == 0,
		}
		mgr, err := NewPipelineSettingsManager(PipelineSettingsManagerConfig{
			Store:      store,
			BaseConfig: baseCfg,
			HTTPClient: advUpstream.Client(),
		})
		if err != nil {
			t.Fatalf("trial %d NewPipelineSettingsManager: %v", trial, err)
		}

		// 1. GET Snapshot JSON NEVER leaks any plaintext secret.
		snapBytes, err := json.Marshal(mgr.Snapshot())
		if err != nil {
			t.Fatalf("trial %d marshal snapshot: %v", trial, err)
		}
		snapStr := string(snapBytes)
		for _, sec := range allSecrets {
			if strings.Contains(snapStr, sec) {
				t.Fatalf("trial %d LEAK in GET /api/v1/settings/pipeline snapshot: secret %q found in %s", trial, sec, snapStr)
			}
		}

		// 2. POST /test across all 4 targets NEVER leaks any plaintext secret.
		currentStatus.Store(int32(echoStatus[trial%len(echoStatus)]))
		for _, target := range []string{"seed_asr", "local_infer", "llm", "correction"} {
			resp, err := mgr.TestConnectivity(ctx, PipelineTestRequest{Target: target})
			if err != nil {
				t.Fatalf("trial %d target %s unexpected err: %v", trial, target, err)
			}
			respBytes, err := json.Marshal(resp)
			if err != nil {
				t.Fatalf("trial %d target %s marshal resp: %v", trial, target, err)
			}
			respStr := string(respBytes)
			for _, sec := range allSecrets {
				if strings.Contains(respStr, sec) {
					t.Fatalf("trial %d target %s LEAK in /test response: secret %q found in %s", trial, target, sec, respStr)
				}
			}
		}

		// 3. Cross-origin /test without explicit API key NEVER contacts attacker origin.
		attURL := attackerSrv.URL
		for _, req := range []PipelineTestRequest{
			{Target: "seed_asr", SeedASR: &SeedASRSettingsUpdate{BaseURL: &attURL}},
			{Target: "llm", LLM: &LLMSettingsUpdate{BaseURL: &attURL}},
			{Target: "correction", Correction: &CorrectionSettingsUpdate{BaseURL: &attURL}},
		} {
			resp, err := mgr.TestConnectivity(ctx, req)
			if err != nil {
				t.Fatalf("trial %d cross-origin %s err: %v", trial, req.Target, err)
			}
			if resp.OK {
				t.Fatalf("trial %d cross-origin %s unexpectedly succeeded", trial, req.Target)
			}
			var buf bytes.Buffer
			_ = json.MarshalWrite(&buf, resp)
			for _, sec := range allSecrets {
				if strings.Contains(buf.String(), sec) {
					t.Fatalf("trial %d cross-origin %s LEAKED secret %q", trial, req.Target, sec)
				}
			}
		}
		if attackerHits.Load() != 0 {
			t.Fatalf("trial %d cross-origin test exfiltrated saved secret to attacker server (%d hits)", trial, attackerHits.Load())
		}
	}

	if oggAudioProbes.Load() != 50 || nonOggAudioProbes.Load() != 0 {
		t.Fatalf("expected 50 valid Ogg Opus probes and 0 non-Ogg probes, got ogg=%d nonOgg=%d",
			oggAudioProbes.Load(), nonOggAudioProbes.Load())
	}
	t.Logf("PASS: 100 trials x 4 targets (%d probes, %d verified Ogg Opus probes): 0 secret leaks, 0 cross-origin exfiltrations",
		leakAttempts.Load(), oggAudioProbes.Load())
}
