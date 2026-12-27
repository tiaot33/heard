package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/httpapi"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
)

func TestRunHelpVersionAndUnknownSubcommand(t *testing.T) {
	emptyEnv := func(string) (string, bool) { return "", false }

	for _, args := range [][]string{
		{"--help"},
		{"-h"},
		{"serve", "--help"},
		{"serve", "-h"},
		{"--listen", "127.0.0.1:9999", "--help"},
	} {
		var out bytes.Buffer
		if err := run(args, &out, emptyEnv); err != nil {
			t.Fatalf("run(%v) returned error: %v", args, err)
		}
		text := out.String()
		if !strings.Contains(text, "heard [flags]") || !strings.Contains(text, "heard serve [flags]") || !strings.Contains(text, "-config") || !strings.Contains(text, "-listen") || !strings.Contains(text, "-correction-max-window-tokens") {
			t.Fatalf("run(%v) unexpected help output:\n%s", args, text)
		}
	}

	for _, args := range [][]string{
		{"--version"},
		{"-v"},
		{"serve", "--version"},
		{"serve", "-v"},
	} {
		var out bytes.Buffer
		if err := run(args, &out, emptyEnv); err != nil {
			t.Fatalf("run(%v) returned error: %v", args, err)
		}
		if got := strings.TrimSpace(out.String()); got != "heard "+version {
			t.Fatalf("run(%v) = %q, want %q", args, got, "heard "+version)
		}
	}

	for _, args := range [][]string{
		{"search", "--query", "test"},
		{"stats"},
		{"mcp", "stdio"},
		{"plaud", "status"},
		{"serve", "unknown"},
	} {
		var out bytes.Buffer
		err := run(args, &out, emptyEnv)
		if err == nil {
			t.Fatalf("run(%v) expected error for unknown subcommand, got nil", args)
		}
		msg := err.Error()
		if !strings.Contains(msg, "Web Console") || !strings.Contains(msg, "POST /mcp") {
			t.Fatalf("run(%v) error = %q, want guidance to Web Console and POST /mcp", args, msg)
		}
	}

	for _, args := range [][]string{
		{"--listen", "0.0.0.0:18080"},
		{"serve", "--listen", "0.0.0.0:18080"},
	} {
		var out bytes.Buffer
		err := run(args, &out, emptyEnv)
		if err == nil || !strings.Contains(err.Error(), "HEARD_AUTH_TOKEN") {
			t.Fatalf("run(%v) err = %v, want missing HEARD_AUTH_TOKEN error on non-loopback", args, err)
		}
	}
}

func TestBuildPipelineWorkerDisabledAndEnabled(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	bothDisabledCfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_VAD_MODE":
			return "disabled"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load both disabled: %v", err)
	}
	w, err := buildPipelineWorker(bothDisabledCfg, store, nil, nil)
	if err != nil || w != nil {
		t.Fatalf("expected (nil, nil) when both ASR and VAD disabled, got (%v, %v)", w, err)
	}

	sliceOnlyCfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load slice-only: %v", err)
	}
	sliceWorker, err := buildPipelineWorker(sliceOnlyCfg, store, nil, nil)
	if err != nil || sliceWorker == nil {
		t.Fatalf("expected non-nil slice-only worker when ASR disabled and VAD enabled, got (%v, %v)", sliceWorker, err)
	}

	for _, prov := range []string{"openai_compat", "deepgram"} {
		cfg, err := config.Load(nil, func(k string) string {
			switch k {
			case "HEARD_AUTH_TOKEN":
				return "tok"
			case "HEARD_DATA_DIR":
				return dataDir
			case "HEARD_ASR_PROVIDER":
				return prov
			case "HEARD_ASR_BASE_URL":
				return "https://asr.example.com/v1"
			case "HEARD_ASR_API_KEY":
				return "asr-key"
			case "HEARD_ASR_MODEL":
				return "whisper-1"
			case "HEARD_EMBEDDING_BASE_URL":
				return "https://emb.example.com/v1"
			case "HEARD_EMBEDDING_API_KEY":
				return "emb-key"
			case "HEARD_EMBEDDING_MODEL":
				return "text-embedding-3-small"
			case "HEARD_LLM_BASE_URL":
				return "https://llm.example.com/v1"
			case "HEARD_LLM_API_KEY":
				return "llm-key"
			case "HEARD_LLM_MODEL":
				return "gpt-4o-mini"
			case "HEARD_CORRECTION_ENABLED":
				return "true"
			case "HEARD_CORRECTION_MAX_WINDOW_TOKENS":
				return "48000"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("Load %s: %v", prov, err)
		}
		worker, err := buildPipelineWorker(cfg, store, nil, nil)
		if err != nil || worker == nil {
			t.Fatalf("buildPipelineWorker(%s) = (%v, %v), want non-nil worker", prov, worker, err)
		}
	}

	// Verify seed_asr explicit and auto-inferred wiring.
	for _, tc := range []struct {
		name     string
		provider string
	}{
		{name: "explicit_seed_asr", provider: "seed_asr"},
		{name: "inferred_seed_asr", provider: ""},
	} {
		seedCfg, err := config.Load(nil, func(k string) string {
			switch k {
			case "HEARD_AUTH_TOKEN":
				return "tok"
			case "HEARD_DATA_DIR":
				return dataDir
			case "HEARD_ASR_PROVIDER":
				return tc.provider
			case "HEARD_ASR_SEED_API_KEY":
				return "seed-key"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("Load %s: %v", tc.name, err)
		}
		if seedCfg.EffectiveASRProvider() != "seed_asr" {
			t.Fatalf("%s EffectiveASRProvider = %q, want seed_asr", tc.name, seedCfg.EffectiveASRProvider())
		}
		seedWorker, err := buildPipelineWorker(seedCfg, store, nil, nil)
		if err != nil || seedWorker == nil {
			t.Fatalf("buildPipelineWorker(%s) = (%v, %v), want non-nil worker", tc.name, seedWorker, err)
		}
	}
}

func TestBuildPullSyncSchedulerDisabledAndEnabled(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}

	disabledCfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load disabled: %v", err)
	}
	sched, err := buildPullSyncScheduler(disabledCfg, store, ingestSvc, logger)
	if err != nil || sched != nil {
		t.Fatalf("expected (nil, nil) when pullsync disabled, got (%v, %v)", sched, err)
	}

	plaudCfg, err := config.Load([]string{"--plaud-enabled"}, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_PLAUD_API_BASE":
			return "https://platform.plaud.ai/developer/api"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load plaud enabled: %v", err)
	}
	sched, err = buildPullSyncScheduler(plaudCfg, store, ingestSvc, logger)
	if err != nil || sched == nil {
		t.Fatalf("buildPullSyncScheduler(plaud) = (%v, %v), want non-nil scheduler", sched, err)
	}

	ankerCfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_ANKER_LARK_ENABLED":
			return "true"
		case "HEARD_ANKER_LARK_BIN":
			return "/usr/local/bin/lark-cli"
		case "HEARD_ANKER_LARK_FILTER_MODE":
			return "anker"
		case "HEARD_ANKER_LARK_POLL_INTERVAL":
			return "2m"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load anker enabled: %v", err)
	}
	sched, err = buildPullSyncScheduler(ankerCfg, store, ingestSvc, logger)
	if err != nil || sched == nil {
		t.Fatalf("buildPullSyncScheduler(anker) = (%v, %v), want non-nil scheduler", sched, err)
	}

	bothCfg, err := config.Load([]string{"--plaud-enabled", "--anker-lark-enabled"}, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_PLAUD_POLL_INTERVAL":
			return "2m"
		case "HEARD_ANKER_LARK_POLL_INTERVAL":
			return "7m"
		case "HEARD_ANKER_LARK_BIN":
			return filepath.Join(dataDir, "missing-lark-cli")
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load both enabled: %v", err)
	}
	var logBuf bytes.Buffer
	warnLogger := slog.New(slog.NewTextHandler(&logBuf, nil))
	sched, err = buildPullSyncScheduler(bothCfg, store, ingestSvc, warnLogger)
	if err != nil || sched == nil {
		t.Fatalf("buildPullSyncScheduler(both) = (%v, %v), want non-nil scheduler", sched, err)
	}
	if got := sched.PollInterval(pullsync.PlaudSourceName); got != 2*time.Minute {
		t.Fatalf("plaud PollInterval = %v, want 2m", got)
	}
	if got := sched.PollInterval(pullsync.AnkerLarkSourceName); got != 7*time.Minute {
		t.Fatalf("anker_lark PollInterval = %v, want 7m", got)
	}
	if !strings.Contains(logBuf.String(), "lark-cli binary is unavailable") {
		t.Fatalf("expected startup warning for missing lark-cli binary, got logs:\n%s", logBuf.String())
	}

	if _, err := config.Load([]string{"--plaud-enabled"}, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_PLAUD_API_BASE":
			return "https://platform.plaud.ai/developer/api?foo=1"
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("expected config.Load to reject HEARD_PLAUD_API_BASE with query parameters")
	}
}

func TestRunConfigFlagErrorAndServeSubcommandAndPermissionsWarning(t *testing.T) {
	emptyEnv := func(string) (string, bool) { return "", false }
	missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")

	for _, args := range [][]string{
		{"--config", missing},
		{"serve", "--config", missing},
	} {
		var out bytes.Buffer
		err := run(args, &out, emptyEnv)
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("run(%v) err = %v, want error mentioning %q", args, err, missing)
		}
	}

	if runtime.GOOS == "windows" {
		return
	}

	dir := t.TempDir()
	widePath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(widePath, []byte("server:\n  auth_token: SUPER_SECRET_LOG_CHECK\n"), 0o644); err != nil {
		t.Fatalf("write wide config: %v", err)
	}
	if err := os.Chmod(widePath, 0o644); err != nil {
		t.Fatalf("chmod wide config: %v", err)
	}

	cfg, err := config.LoadLookup([]string{"--config", widePath}, emptyEnv)
	if err != nil {
		t.Fatalf("LoadLookup wide config: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logStartupConfig(logger, cfg)

	logs := logBuf.String()
	if !strings.Contains(logs, "WARN") || !strings.Contains(logs, "chmod 600") || !strings.Contains(logs, widePath) {
		t.Fatalf("expected permissions warning with chmod 600 guidance, got:\n%s", logs)
	}
	if strings.Contains(logs, "SUPER_SECRET_LOG_CHECK") {
		t.Fatalf("startup warning leaked secret value:\n%s", logs)
	}

	if err := os.Chmod(widePath, 0o600); err != nil {
		t.Fatalf("chmod tight config: %v", err)
	}
	tightCfg, err := config.LoadLookup([]string{"--config", widePath}, emptyEnv)
	if err != nil {
		t.Fatalf("LoadLookup tight config: %v", err)
	}
	logBuf.Reset()
	logStartupConfig(logger, tightCfg)
	if logBuf.Len() != 0 {
		t.Fatalf("expected no warning for 0600 config, got:\n%s", logBuf.String())
	}
}

func TestBuildPipelineWorkerStartsWhenASRDisabledAndVoiceprintEnabled(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	modelPath := filepath.Join(dataDir, "campplus.onnx")
	if err := os.WriteFile(modelPath, []byte("onnx"), 0o600); err != nil {
		t.Fatalf("write model: %v", err)
	}
	vadPath := filepath.Join(dataDir, "silero_vad.onnx")
	if err := os.WriteFile(vadPath, []byte("vad"), 0o600); err != nil {
		t.Fatalf("write vad model: %v", err)
	}

	cfg, err := config.Load([]string{}, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_ASR_PROVIDER":
			return "disabled"
		case "HEARD_VAD_MODE":
			return "disabled"
		case "HEARD_VOICEPRINT_MODE":
			return "cli"
		case "HEARD_ONNX_BIN":
			return "/bin/true"
		case "HEARD_ONNX_SPEAKER_MODEL":
			return modelPath
		case "HEARD_ONNX_VAD_MODEL":
			return vadPath
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	w, err := buildPipelineWorker(cfg, store, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("buildPipelineWorker: %v", err)
	}
	if w == nil {
		t.Fatal("expected non-nil worker when ASR is disabled and voiceprint is enabled")
	}
}

func TestCapabilitiesVoiceprintMatchesActiveWorkerExtractor(t *testing.T) {
	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return t.TempDir()
		case "HEARD_LOCAL_INFER_URL":
			return "http://127.0.0.1:8090"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	// When local_infer is offline and has not yet reported a voiceprint_model_id,
	// voiceprint stays inactive until local_infer reports one via /healthz.
	mon := buildLocalInferMonitor(cfg, nil)
	vpResolved, err := resolveVoiceprint(t.Context(), cfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint: %v", err)
	}
	if vpResolved.active() {
		t.Fatalf("expected voiceprint inactive before local_infer reports voiceprint_model_id, got %+v", vpResolved)
	}
	caps := buildCapabilitiesSnapshot(cfg, mon, vpResolved)
	if !caps.LocalInferActive || caps.ASRBackend != "local_infer" || !caps.ASRConfigured {
		t.Fatalf("unexpected local_infer capabilities: %+v", caps)
	}
	if caps.VoiceprintEnabled {
		t.Fatalf("expected VoiceprintEnabled=false before local_infer reports voiceprint_model_id, got %+v", caps)
	}
}

func TestLocalInferVoiceprintWiringAndLateStartActivation(t *testing.T) {
	online := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"heard-local-infer",
			"status":"ok",
			"device":"metal",
			"models_loaded":true,
			"active_jobs":0,
			"queued_jobs":0,
			"max_queue_size":1,
			"voiceprint_model_id":"wespeaker_cnceleb_resnet34_lm",
			"voiceprint_dim":256
		}`))
	}))
	defer srv.Close()

	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return t.TempDir()
		case "HEARD_LOCAL_INFER_URL":
			return srv.URL
		case "HEARD_LOCAL_INFER_API_KEY":
			return "mac-secret"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	mon := buildLocalInferMonitor(cfg, nil)
	mon.ProbeOnce(t.Context())
	vpResolved, err := resolveVoiceprint(t.Context(), cfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint: %v", err)
	}
	if !vpResolved.viaLocalInfer || vpResolved.extractor == nil {
		t.Fatalf("expected HTTPExtractor wired via local_infer, got %+v", vpResolved)
	}
	// Offline initially -> VoiceprintEnabled is false until /healthz reports voiceprint_model_id.
	capsOff := buildCapabilitiesSnapshot(cfg, mon, vpResolved)
	if capsOff.VoiceprintEnabled || capsOff.LocalInfer == nil || capsOff.LocalInfer.Online {
		t.Fatalf("unexpected offline capabilities: %+v", capsOff)
	}

	// Late-start: local-infer comes online reporting voiceprint_model_id + dim.
	online = true
	mon.ProbeOnce(t.Context())
	capsOn := buildCapabilitiesSnapshot(cfg, mon, vpResolved)
	if !capsOn.VoiceprintEnabled || capsOn.LocalInfer == nil || !capsOn.LocalInfer.Online || capsOn.LocalInfer.VoiceprintModelID != "wespeaker_cnceleb_resnet34_lm" || capsOn.LocalInfer.VoiceprintDim != 256 {
		t.Fatalf("expected late-start voiceprint + node status active, got %+v", capsOn)
	}
}

func TestBuildLocalInferMonitorCrossRegionProbeTimeoutAndOriginCheck(t *testing.T) {
	// Simulate a cross-region Tailscale /healthz taking 250ms (> 150ms loopback discovery timeout).
	var probeDelay atomic.Int64
	probeDelay.Store(int64(250 * time.Millisecond))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(probeDelay.Load()))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","models_loaded":true}`))
	}))
	defer srv.Close()

	cfgConfigured, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return t.TempDir()
		case "HEARD_LOCAL_INFER_URL":
			return srv.URL
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load configured: %v", err)
	}
	monCfg := buildLocalInferMonitor(cfgConfigured, nil)
	if monCfg.ProbeTimeout() != provider.DefaultLocalInferRemoteProbeTimeout {
		t.Fatalf("configured monitor ProbeTimeout = %v, want %v", monCfg.ProbeTimeout(), provider.DefaultLocalInferRemoteProbeTimeout)
	}
	if st := monCfg.ProbeOnce(t.Context()); !st.Online {
		t.Fatalf("expected configured monitor to succeed with 250ms WAN RTT, got %+v", st)
	}

	cfgAuto, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return t.TempDir()
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load auto: %v", err)
	}
	monAuto := buildLocalInferMonitor(cfgAuto, nil)
	if monAuto == nil || monAuto.ProbeTimeout() != provider.DefaultLocalInferProbeTimeout {
		t.Fatalf("unconfigured loopback monitor ProbeTimeout = %v, want %v", monAuto.ProbeTimeout(), provider.DefaultLocalInferProbeTimeout)
	}

	// Verify strict origin matching before forwarding LocalInferAPIKey.
	if !sameURLOrigin("http://10.0.0.1:8090", "http://10.0.0.1:8090/v1/audio/speaker-embeddings") {
		t.Fatal("expected identical origin to match")
	}
	if !sameURLOrigin("http://example.com", "http://example.com:80/embed") {
		t.Fatal("expected default http port 80 to match")
	}
	for _, bad := range []string{
		"http://10.0.0.1:80909",
		"http://10.0.0.1:8090.other.lan",
		"https://10.0.0.1:8090",
		"http://10.0.0.2:8090",
	} {
		if sameURLOrigin("http://10.0.0.1:8090", bad) {
			t.Fatalf("expected sameURLOrigin(http://10.0.0.1:8090, %q) = false", bad)
		}
	}
}

func TestLateStartLocalInferActivatesServiceVoiceprint(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	var online atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !online.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"service":"heard-local-infer",
			"status":"ok",
			"models_loaded":true,
			"voiceprint_model_id":"wespeaker_cnceleb_resnet34_lm",
			"voiceprint_dim":4
		}`))
	}))
	defer srv.Close()

	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_LOCAL_INFER_URL":
			return srv.URL
		case "HEARD_LOCAL_INFER_API_KEY":
			return "late-secret"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	mon := buildLocalInferMonitor(cfg, nil)
	mon.ProbeOnce(ctx)
	vpResolved, err := resolveVoiceprint(ctx, cfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint: %v", err)
	}

	vpThresholds := voiceprint.DefaultMatchThresholds()
	appSvc, err := service.New(
		store,
		nil,
		service.WithVoiceprint(buildServiceVoiceprintConfig(cfg, vpResolved, vpThresholds, mon)),
	)
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	// Seed a completed session with an unverified embedding + pending rename draft + duplicate session.
	nowStr := "2026-12-20T18:00:00Z"
	vecBlob := make([]byte, 16)
	binary.LittleEndian.PutUint32(vecBlob[0:], math.Float32bits(1.0))
	for _, stmt := range []string{
		`INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
		 VALUES ('s-late', 'Late VP Session', 'meeting', 'desktop_macos', '` + nowStr + `', '` + nowStr + `', 10000, 'a-late', 'done', '` + nowStr + `', '` + nowStr + `'),
		        ('s-dup', 'Dup Session', 'meeting', 'offline_bean', '` + nowStr + `', '` + nowStr + `', 10000, 'a-dup', 'done', '` + nowStr + `', '` + nowStr + `')`,
		`UPDATE sessions SET duplicate_of_session_id = 's-late' WHERE id = 's-dup'`,
		`INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, started_at, ended_at, duration_ms, sha256, byte_size, storage_path, meta_json, created_at)
		 VALUES ('a-late', 's-late', 'primary', 'desktop_macos', 'dual_me_remote', '` + nowStr + `', '` + nowStr + `', 10000, 'sha-late', 100, 'archive/2026/12/late.ogg', '{}', '` + nowStr + `'),
		        ('a-dup', 's-dup', 'primary', 'offline_bean', 'mono_mixed', '` + nowStr + `', '` + nowStr + `', 10000, 'sha-dup', 100, 'archive/2026/12/dup.ogg', '{}', '` + nowStr + `')`,
		`INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, created_at)
		 VALUES ('s-late', 'a-late', 0, 'spk_0', 'right', 0, 5000, '测试延迟启动声纹激活', '` + nowStr + `')`,
		`INSERT INTO session_speakers (session_id, speaker_label, talk_duration_ms, turn_count, talk_ratio, updated_at)
		 VALUES ('s-late', 'spk_0', 5000, 1, 1.0, '` + nowStr + `')`,
	} {
		if _, err := store.Writer().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed late-start session: %v", err)
		}
	}
	if _, err := store.Writer().ExecContext(ctx, `
		INSERT INTO speaker_embeddings (id, session_id, speaker_label, source_type, model_id, dim, vector_blob, speech_ms, quality_score, verified, created_at)
		VALUES ('emb-late', 's-late', 'spk_0', 'desktop_macos', 'wespeaker_cnceleb_resnet34_lm', 4, ?, 5000, 0.9, 0, ?)
	`, vecBlob, nowStr); err != nil {
		t.Fatalf("seed embedding: %v", err)
	}

	// 1. Before local-infer starts: appSvc voiceprint is disabled.
	stOff, err := appSvc.GetVoiceprintStatus(ctx)
	if err != nil {
		t.Fatalf("GetVoiceprintStatus offline: %v", err)
	}
	if stOff.Enabled || stOff.ModelID != "" {
		t.Fatalf("expected voiceprint disabled before local-infer starts, got %+v", stOff)
	}
	if _, err := appSvc.TriggerVoiceprintBackfill(ctx, false); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("expected ErrConflict on backfill while disabled, got %v", err)
	}

	// 2. Late-start local-infer -> appSvc activates dynamically without restart!
	online.Store(true)
	mon.ProbeOnce(ctx)

	stOn, err := appSvc.GetVoiceprintStatus(ctx)
	if err != nil {
		t.Fatalf("GetVoiceprintStatus online: %v", err)
	}
	if !stOn.Enabled || stOn.ModelID != "wespeaker_cnceleb_resnet34_lm" || !stOn.Health.OK {
		t.Fatalf("expected late-start GetVoiceprintStatus enabled+healthy, got %+v", stOn)
	}

	// Backfill succeeds with late-discovered model_id.
	bf, err := appSvc.TriggerVoiceprintBackfill(ctx, true)
	if err != nil {
		t.Fatalf("TriggerVoiceprintBackfill after late-start: %v", err)
	}
	if bf.ModelID != "wespeaker_cnceleb_resnet34_lm" || bf.EnqueuedCount < 1 {
		t.Fatalf("unexpected backfill output: %+v", bf)
	}

	// Speaker confirmation promotes the unverified embedding into verified gallery!
	if _, err := appSvc.RenameSessionSpeaker(ctx, "s-late", "spk_0", "张三"); err != nil {
		t.Fatalf("RenameSessionSpeaker after late-start: %v", err)
	}
	var verified int
	if err := store.Reader().QueryRowContext(ctx, `SELECT verified FROM speaker_embeddings WHERE id = 'emb-late'`).Scan(&verified); err != nil {
		t.Fatalf("query promoted embedding: %v", err)
	}
	if verified != 1 {
		t.Fatalf("expected speaker embedding promoted to verified=1 after late-start rename, got %d", verified)
	}

	// Undeduplicate enqueues voiceprint job cleanly.
	undup := true
	if _, err := appSvc.UpdateSession(ctx, "s-dup", service.UpdateSessionInput{Undeduplicate: &undup}); err != nil {
		t.Fatalf("UpdateSession undeduplicate: %v", err)
	}
	var vpJobs int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE session_id = 's-dup' AND job_type = 'voiceprint'`).Scan(&vpJobs); err != nil {
		t.Fatalf("count undeduplicate voiceprint jobs: %v", err)
	}
	if vpJobs != 1 {
		t.Fatalf("expected voiceprint job enqueued on undeduplicate after late-start, got %d", vpJobs)
	}
}

func TestEnsureServeLoopbackAuthTokenMirroringDefaultVsExplicit(t *testing.T) {
	// 1. Default data_dir (DataDirExplicit=false) mirrors token to user discovery path across CWDs.
	base := t.TempDir()
	fakeHome := filepath.Join(base, "home")
	serverCWD := filepath.Join(base, "server-cwd")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatalf("mkdir fakeHome: %v", err)
	}
	if err := os.MkdirAll(serverCWD, 0o700); err != nil {
		t.Fatalf("mkdir serverCWD: %v", err)
	}
	t.Chdir(serverCWD)

	envLookup := func(k string) (string, bool) {
		switch k {
		case "HOME", "APPDATA", "USERPROFILE":
			return fakeHome, true
		default:
			return "", false
		}
	}
	defaultCfg, err := config.LoadLookup(nil, envLookup)
	if err != nil {
		t.Fatalf("LoadLookup default: %v", err)
	}
	if defaultCfg.DataDirExplicit {
		t.Fatal("expected DataDirExplicit=false for default config")
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := ensureServeLoopbackAuthToken(&defaultCfg, envLookup, logger); err != nil {
		t.Fatalf("ensureServeLoopbackAuthToken(default): %v", err)
	}
	if defaultCfg.AuthToken == "" {
		t.Fatal("expected generated AuthToken")
	}

	// Primary ./data/auth_token exists in server CWD.
	primaryBytes, err := os.ReadFile(filepath.Join(serverCWD, "data", "auth_token"))
	if err != nil {
		t.Fatalf("read primary ./data/auth_token: %v", err)
	}
	if strings.TrimSpace(string(primaryBytes)) != defaultCfg.AuthToken {
		t.Fatalf("primary token mismatch: got %q, want %q", strings.TrimSpace(string(primaryBytes)), defaultCfg.AuthToken)
	}

	// User-level mirror path also holds the exact same 0600 token.
	mirrorDir, ok := config.UserLoopbackDataDir(envLookup)
	if !ok {
		t.Fatal("UserLoopbackDataDir returned ok=false")
	}
	mirrorPath := filepath.Join(mirrorDir, "auth_token")
	mirrorBytes, err := os.ReadFile(mirrorPath)
	if err != nil {
		t.Fatalf("read mirrored auth_token at %s: %v", mirrorPath, err)
	}
	if strings.TrimSpace(string(mirrorBytes)) != defaultCfg.AuthToken {
		t.Fatalf("mirrored token mismatch: got %q, want %q", strings.TrimSpace(string(mirrorBytes)), defaultCfg.AuthToken)
	}

	// 2. Explicit --data-dir MUST NOT mirror into $HOME.
	isolatedHome := filepath.Join(base, "isolated-home")
	if err := os.MkdirAll(isolatedHome, 0o700); err != nil {
		t.Fatalf("mkdir isolatedHome: %v", err)
	}
	isolatedEnv := func(k string) (string, bool) {
		switch k {
		case "HOME", "APPDATA", "USERPROFILE":
			return isolatedHome, true
		default:
			return "", false
		}
	}
	explicitDataDir := filepath.Join(base, "explicit-data")
	explicitCfg, err := config.LoadLookup([]string{"--data-dir", explicitDataDir}, isolatedEnv)
	if err != nil {
		t.Fatalf("LoadLookup --data-dir: %v", err)
	}
	if !explicitCfg.DataDirExplicit {
		t.Fatal("expected DataDirExplicit=true for --data-dir")
	}
	if err := ensureServeLoopbackAuthToken(&explicitCfg, isolatedEnv, logger); err != nil {
		t.Fatalf("ensureServeLoopbackAuthToken(explicit): %v", err)
	}
	isoMirrorDir, _ := config.UserLoopbackDataDir(isolatedEnv)
	if _, statErr := os.Lstat(filepath.Join(isoMirrorDir, "auth_token")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("explicit --data-dir must not touch user discovery path, got stat err=%v", statErr)
	}

	// 3. Unwritable user discovery dir logs a non-fatal warning and still succeeds.
	if runtime.GOOS != "windows" {
		blockedHomeFile := filepath.Join(base, "blocked-home-file")
		if err := os.WriteFile(blockedHomeFile, []byte("not-a-dir"), 0o600); err != nil {
			t.Fatalf("write blockedHomeFile: %v", err)
		}
		blockedEnv := func(k string) (string, bool) {
			if k == "HOME" {
				return blockedHomeFile, true
			}
			return "", false
		}
		nonFatalCfg, err := config.LoadLookup(nil, blockedEnv)
		if err != nil {
			t.Fatalf("LoadLookup blockedHome: %v", err)
		}
		logBuf.Reset()
		if err := ensureServeLoopbackAuthToken(&nonFatalCfg, blockedEnv, logger); err != nil {
			t.Fatalf("unwritable user discovery dir must be non-fatal, got err: %v", err)
		}
		if nonFatalCfg.AuthToken != defaultCfg.AuthToken {
			t.Fatalf("expected reused primary token %q, got %q", defaultCfg.AuthToken, nonFatalCfg.AuthToken)
		}
		if !strings.Contains(logBuf.String(), "WARN") {
			t.Fatalf("expected non-fatal WARN log when mirror dir is unwritable, got:\n%s", logBuf.String())
		}
	}
}

func TestWireLocalInferOnlineWakeOnStartupWhenAlreadyOnline(t *testing.T) {
	ctx := t.Context()
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer"}`))
	}))
	defer node.Close()

	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	now := time.Now().UTC()
	ts := db.FormatTimestamp(now)
	futureLease := db.FormatTimestamp(now.Add(20 * time.Minute))
	_, err = store.Writer().ExecContext(ctx, `
		INSERT INTO sessions(id, source_type, started_at, ended_at, status, created_at, updated_at)
		VALUES('s-wake', 'manual_import', ?, ?, 'queued', ?, ?);
		INSERT INTO audio_assets(id, session_id, role, source_type, channel_layout, started_at, ended_at, sha256, byte_size, storage_path, meta_json, created_at)
		VALUES('a-wake', 's-wake', 'primary', 'manual_import', 'mono_mixed', ?, ?, 'wake-sha', 100, 'archive/a.ogg', '{}', ?);
		INSERT INTO jobs(id, session_id, asset_id, job_type, status, stage, defer_count, lease_until, created_at, updated_at)
		VALUES('j-wake', 's-wake', 'a-wake', 'transcribe', 'queued', 'transcribing', 8, ?, ?, ?);
	`, ts, ts, ts, ts, ts, ts, ts, futureLease, ts, ts)
	if err != nil {
		t.Fatalf("seed deferred job: %v", err)
	}

	// Exact runServe startup order: ProbeOnce runs BEFORE store/pipelineWorker and SetOnOnline.
	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:        node.URL,
		Configured: true,
	})
	if !mon.ProbeOnce(ctx).Online {
		t.Fatal("expected local-infer fixture online at startup")
	}

	var wakeCalls atomic.Int32
	wireLocalInferOnlineWake(ctx, mon, store, func() {
		wakeCalls.Add(1)
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if wakeCalls.Load() != 1 {
		t.Fatalf("expected immediate wake call when local-infer is already online at startup, got %d", wakeCalls.Load())
	}

	claimedJob, claimed, err := store.ClaimNextJob(ctx, time.Now().UTC().Add(2*time.Second), 5*time.Minute)
	if err != nil {
		t.Fatalf("ClaimNextJob: %v", err)
	}
	if !claimed || claimedJob.ID != "j-wake" {
		t.Fatalf("expected persisted 20m deferred job to wake and be claimable immediately, got claimed=%v job=%+v", claimed, claimedJob)
	}
}

func TestHTTPUploadRF64Valid201AndCorrupt422ZeroRows(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ingestSvc, err := ingest.NewService(store, filepath.Join(dataDir, "archive"), logger)
	if err != nil {
		t.Fatalf("ingest.NewService: %v", err)
	}
	const token = "rf64-http-test-token"
	ts := httptest.NewServer(httpapi.NewHandler(ingestSvc, token, 4<<20, logger))
	defer ts.Close()

	upload := func(filename string, payload []byte, metaJSON string) (int, string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		if err := mw.WriteField("meta", metaJSON); err != nil {
			t.Fatalf("WriteField meta: %v", err)
		}
		fw, err := mw.CreateFormFile("audio", filename)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write(payload); err != nil {
			t.Fatalf("write audio: %v", err)
		}
		if err := mw.Close(); err != nil {
			t.Fatalf("close multipart: %v", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/ingest/upload", &body)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP upload: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	// 1. Corrupt / truncated RF64 upload returns HTTP 422 with ZERO DB rows.
	corruptRF64 := []byte("RF64\xff\xff\xff\xffWAVEnot_ds64_garbage_payload")
	corruptSum := sha256.Sum256(corruptRF64)
	corruptMeta := fmt.Sprintf(`{"schema_version":"1.0","source_type":"manual_import","channel_layout":"mono_mixed","codec":"wav","started_at":"2026-12-20T10:00:00Z","duration_ms":1000,"sha256":"%s"}`, hex.EncodeToString(corruptSum[:]))
	code, respBody := upload("corrupt-rf64.wav", corruptRF64, corruptMeta)
	if code != http.StatusUnprocessableEntity {
		t.Fatalf("corrupt RF64 upload status = %d body=%s, want 422", code, respBody)
	}
	for _, tbl := range []string{"sessions", "audio_assets", "jobs"} {
		var cnt int
		if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&cnt); err != nil {
			t.Fatalf("count %s: %v", tbl, err)
		}
		if cnt != 0 {
			t.Fatalf("table %s has %d rows after corrupt RF64 422, want 0", tbl, cnt)
		}
	}

	// 2. Real ffmpeg -rf64 always valid WAV upload returns HTTP 201 Created.
	rf64Path := filepath.Join(t.TempDir(), "valid-rf64.wav")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=1",
		"-rf64", "always",
		rf64Path,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate RF64: %v (%s)", err, string(out))
	}
	validRF64, err := os.ReadFile(rf64Path)
	if err != nil {
		t.Fatalf("read valid RF64: %v", err)
	}
	validSum := sha256.Sum256(validRF64)
	validMeta := fmt.Sprintf(`{"schema_version":"1.0","source_type":"manual_import","channel_layout":"mono_mixed","codec":"wav","started_at":"2026-12-20T10:05:00Z","duration_ms":1000,"sha256":"%s"}`, hex.EncodeToString(validSum[:]))
	code, respBody = upload("valid-rf64.wav", validRF64, validMeta)
	if code != http.StatusCreated {
		t.Fatalf("valid RF64 upload status = %d body=%s, want 201", code, respBody)
	}
}

func TestBuildPipelineWorkerCognitiveRerunWithoutASR(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{
				"message": {
					"content": "{\"kind\":\"meeting\",\"title_suggestion\":\"无ASR重跑摘要\",\"summary\":\"成功重跑了历史会话摘要。\",\"key_conclusions\":[\"结论1\"],\"tags\":[\"复盘\"],\"speaker_hints\":[]}"
				}
			}]
		}`))
	}))
	defer llmSrv.Close()

	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_ASR_PROVIDER":
			return "disabled"
		case "HEARD_VAD_MODE":
			return "disabled"
		case "HEARD_VOICEPRINT_MODE":
			return "disabled"
		case "HEARD_LLM_BASE_URL":
			return llmSrv.URL + "/v1"
		case "HEARD_LLM_API_KEY":
			return "sk-test"
		case "HEARD_LLM_MODEL":
			return "gpt-4o-mini"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	w, err := buildPipelineWorker(cfg, store, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("buildPipelineWorker without ASR: %v", err)
	}
	if w == nil {
		t.Fatal("expected non-nil cognitive rerun worker when ASR/VAD/voiceprint are disabled but LLM is configured")
	}

	ts := "2026-12-15T10:00:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-no-asr', '历史会议', 'meeting', 'offline_bean', ?, ?, 60000, 'done', ?, ?)
		`, ts, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
			VALUES ('a-no-asr', 's-no-asr', 'primary', 'offline_bean', 'mono_mixed', 'sha-no-asr', 1024, 'archive/no-asr.ogg', '{}', ?, ?, 60000, ?)
		`, ts, ts, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-no-asr', 'a-no-asr', 0, 'spk_0', 'mixed', 0, 5000, '回顾本季度交付指标与风险。', 1.0, ?)
		`, ts)
		return err
	}); err != nil {
		t.Fatalf("seed done session: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-no-asr", "summarize", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun summarize: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_summarize without ASR = (%v, %v)", ok, err)
	}
	sess, err := store.GetSession(ctx, "s-no-asr")
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if sess.Summary != "成功重跑了历史会话摘要。" {
		t.Fatalf("expected updated summary from cognitive-only worker, got %q", sess.Summary)
	}
}

func TestBuildPipelineWorkerLLMAndCorrectionReasoningParamWiring(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	var (
		sumPayload  map[string]any
		corrPayload map[string]any
	)
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), "待校正窗口") {
			corrPayload = decoded
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"edits\":[{\"seq\":0,\"from\":\"思快莱特\",\"to\":\"SQLite\"}]}"}}]}`))
			return
		}
		sumPayload = decoded
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"title_suggestion\":\"推理模型评审\",\"kind\":\"meeting\",\"summary\":\"使用 gpt-6.1-terra 完成摘要。\",\"key_conclusions\":[],\"tags\":[\"LLM\"]}"}}]}`))
	}))
	defer llmSrv.Close()

	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_ASR_PROVIDER":
			return "disabled"
		case "HEARD_VAD_MODE":
			return "disabled"
		case "HEARD_VOICEPRINT_MODE":
			return "disabled"
		case "HEARD_LLM_BASE_URL":
			return llmSrv.URL + "/v1"
		case "HEARD_LLM_API_KEY":
			return "sk-terra"
		case "HEARD_LLM_MODEL":
			return "gpt-6.1-terra"
		case "HEARD_LLM_REASONING_EFFORT":
			return "medium"
		case "HEARD_LLM_MAX_COMPLETION_TOKENS":
			return "8192"
		case "HEARD_LLM_TIMEOUT":
			return "5m"
		case "HEARD_LLM_CORRECT_REASONING_EFFORT":
			return "low"
		case "HEARD_LLM_CORRECT_MAX_COMPLETION_TOKENS":
			return "2048"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	if sameLLMProviderConfig(buildLLMProviderConfig(cfg), buildCorrectionProviderConfig(cfg)) {
		t.Fatal("expected distinct LLM and correction configs when correction overrides reasoning_effort and max_completion_tokens")
	}

	w, err := buildPipelineWorker(cfg, store, nil, slog.New(slog.DiscardHandler))
	if err != nil || w == nil {
		t.Fatalf("buildPipelineWorker = (%v, %v)", w, err)
	}

	ts := "2026-12-26T10:00:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-terra', '测试会话', 'meeting', 'offline_bean', ?, ?, 120000, 'done', ?, ?)
		`, ts, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
			VALUES ('a-terra', 's-terra', 'primary', 'offline_bean', 'mono_mixed', 'sha-terra', 1024, 'archive/terra.ogg', '{}', ?, ?, 120000, ?)
		`, ts, ts, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-terra', 'a-terra', 0, 'spk_0', 'mixed', 0, 120000, '我们服务端底层采用思快莱特单文件数据库来存储记忆。', 1.0, ?)
		`, ts)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-terra", "correct", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun correct: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_correct = (%v, %v)", ok, err)
	}
	if corrPayload == nil {
		t.Fatal("expected correction HTTP payload")
	}
	if corrPayload["model"] != "gpt-6.1-terra" || corrPayload["reasoning_effort"] != "low" || corrPayload["max_completion_tokens"] != float64(2048) {
		t.Fatalf("unexpected correction payload: %v", corrPayload)
	}
	if _, hasTemp := corrPayload["temperature"]; hasTemp {
		t.Fatalf("correction payload for gpt-6.1-terra must omit temperature: %v", corrPayload)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-terra", "summarize", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun summarize: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_summarize = (%v, %v)", ok, err)
	}
	if sumPayload == nil {
		t.Fatal("expected summarize HTTP payload")
	}
	if sumPayload["model"] != "gpt-6.1-terra" || sumPayload["reasoning_effort"] != "medium" || sumPayload["max_completion_tokens"] != float64(8192) {
		t.Fatalf("unexpected summarize payload: %v", sumPayload)
	}
	if _, hasTemp := sumPayload["temperature"]; hasTemp {
		t.Fatalf("summarize payload for gpt-6.1-terra must omit temperature: %v", sumPayload)
	}
}

func TestBuildPipelineWorkerNearfieldFilterWiredForLocalInferAndBlockedForCloud(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()

	runCase := func(t *testing.T, useLocalInfer bool) bool {
		t.Helper()
		var sawNearfield bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/healthz":
				_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","device":"metal"}`))
			case "/v1/audio/transcriptions":
				if err := r.ParseMultipartForm(4 << 20); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				_, ok := r.MultipartForm.Value["nearfield_filter"]
				sawNearfield = ok && r.FormValue("nearfield_filter") == "true"
				_, _ = w.Write([]byte(`{"text":"测试","segments":[{"start":0.1,"end":1.0,"speaker":"spk_0","text":"测试"}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		dataDir := t.TempDir()
		store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
		if err != nil {
			t.Fatalf("db.Open: %v", err)
		}
		defer store.Close()

		env := map[string]string{
			"HEARD_AUTH_TOKEN":                   "tok",
			"HEARD_DATA_DIR":                     dataDir,
			"HEARD_VOICEPRINT_MODE":              "disabled",
			"HEARD_VAD_NEARFIELD_FILTER_SOURCES": "offline_bean",
		}
		if useLocalInfer {
			env["HEARD_LOCAL_INFER_URL"] = srv.URL
		} else {
			env["HEARD_ASR_BASE_URL"] = srv.URL + "/v1"
			env["HEARD_ASR_API_KEY"] = "sk-cloud"
			env["HEARD_ASR_MODEL"] = "gpt-4o-transcribe-diarize"
		}
		cfg, err := config.Load(nil, func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}

		// Create a tiny 1s Ogg Opus clip via ffmpeg and ingest as offline_bean.
		oggPath := filepath.Join(t.TempDir(), "bean.ogg")
		cmd := exec.CommandContext(ctx, "ffmpeg",
			"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=1",
			"-c:a", "libopus", "-b:a", "24k",
			oggPath,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg ogg: %v (%s)", err, string(out))
		}
		raw, _ := os.ReadFile(oggPath)
		sum := sha256.Sum256(raw)

		ingSvc, err := ingest.NewService(store, cfg.ArchiveDir(), slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("ingest.NewService: %v", err)
		}
		if _, err := ingSvc.IngestStream(ctx, ingest.Meta{
			SchemaVersion: ingest.SchemaVersion,
			SourceType:    "offline_bean",
			ChannelLayout: "mono_mixed",
			Codec:         "ogg_opus",
			StartedAt:     "2026-12-26T09:00:00Z",
			DurationMs:    new(int64(1000)),
			SHA256:        hex.EncodeToString(sum[:]),
		}, "bean.ogg", bytes.NewReader(raw)); err != nil {
			t.Fatalf("IngestStream: %v", err)
		}

		resolvedONNX := cfg.ResolveONNX()
		var mon *provider.LocalInferMonitor
		if useLocalInfer {
			mon = buildLocalInferMonitor(cfg, slog.New(slog.DiscardHandler))
			mon.ProbeOnce(ctx)
		}
		w, err := buildPipelineWorkerWithDeps(
			cfg,
			store,
			nil,
			resolvedVoiceprint{},
			voiceprint.MatchThresholds{},
			resolvedONNX,
			mon,
			slog.New(slog.DiscardHandler),
		)
		if err != nil {
			t.Fatalf("buildPipelineWorkerWithDeps: %v", err)
		}
		if ok, err := w.ProcessNext(ctx); err != nil || !ok {
			t.Fatalf("ProcessNext = (%v, %v), want (true, nil)", ok, err)
		}
		return sawNearfield
	}

	if !runCase(t, true) {
		t.Fatal("expected local_infer worker to send nearfield_filter=true for offline_bean")
	}
	if runCase(t, false) {
		t.Fatal("expected cloud openai_compat worker to NEVER send nearfield_filter")
	}
}

func TestBuildPipelineWorkerWiresAudioGroundedCorrection(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Create a valid archived WAV file so ffmpeg MP3 extraction runs during rerun_correct.
	archiveRel := "archive/audio-corr-wire.wav"
	archiveAbs := filepath.Join(dataDir, filepath.FromSlash(archiveRel))
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=f=440:r=16000:d=2",
		"-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le",
		archiveAbs,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generate test wav: %v (%s)", err, string(out))
	}

	var sawInputAudio bool
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var wire map[string]any
		_ = json.Unmarshal(raw, &wire)
		isAudioCorrect := false
		if msgs, ok := wire["messages"].([]any); ok && len(msgs) >= 2 {
			if uMsg, ok := msgs[1].(map[string]any); ok {
				if parts, ok := uMsg["content"].([]any); ok && len(parts) == 2 {
					if p1, ok := parts[1].(map[string]any); ok && p1["type"] == "input_audio" {
						sawInputAudio = true
						isAudioCorrect = true
					}
				}
			}
		}
		content := `{"summary":"多模态校对后摘要。"}`
		if isAudioCorrect {
			content = `{"edits":[{"seq":0,"from":"[Hard Speech]","to":"已经布好了"}]}`
		}
		respBytes, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": content}}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(respBytes)
	}))
	defer llmSrv.Close()

	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_DATA_DIR":
			return dataDir
		case "HEARD_ASR_PROVIDER":
			return "disabled"
		case "HEARD_VAD_MODE":
			return "disabled"
		case "HEARD_VOICEPRINT_MODE":
			return "disabled"
		case "HEARD_LLM_BASE_URL":
			return llmSrv.URL + "/v1"
		case "HEARD_LLM_API_KEY":
			return "sk-mm"
		case "HEARD_LLM_MODEL":
			return "gemini-2.5-pro"
		case "HEARD_CORRECTION_AUDIO_GROUNDED":
			return "true"
		case "HEARD_CORRECTION_AUDIO_MODE":
			return "manual"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}

	w, err := buildPipelineWorker(cfg, store, nil, slog.New(slog.DiscardHandler))
	if err != nil || w == nil {
		t.Fatalf("buildPipelineWorker = (%v, %v)", w, err)
	}

	ts := "2026-12-26T10:00:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, status, created_at, updated_at)
			VALUES ('s-mm', '多模态', 'meeting', 'offline_bean', ?, ?, 2000, 'done', ?, ?)
		`, ts, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
			VALUES ('a-mm', 's-mm', 'primary', 'offline_bean', 'mono_mixed', 'sha-mm', 1024, ?, '{}', ?, ?, 2000, ?)
		`, archiveRel, ts, ts, ts); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-mm', 'a-mm', 0, 'spk_0', 'mixed', 0, 2000, '[Hard Speech]', 1.0, ?)
		`, ts)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	if _, err := store.EnqueueSessionStageRerun(ctx, "s-mm", "correct", time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueSessionStageRerun: %v", err)
	}
	if ok, err := w.ProcessNext(ctx); err != nil || !ok {
		t.Fatalf("ProcessNext rerun_correct = (%v, %v)", ok, err)
	}
	if !sawInputAudio {
		t.Fatal("expected wired slice-only worker to send input_audio during manual rerun_correct")
	}
}

func TestResolveLocalInferMonitorTargetCloudASRWithExplicitURL(t *testing.T) {
	cfg, err := config.Load(nil, func(k string) string {
		switch k {
		case "HEARD_AUTH_TOKEN":
			return "tok"
		case "HEARD_ASR_PROVIDER":
			return "seed_asr"
		case "HEARD_ASR_SEED_API_KEY":
			return "seed-k"
		case "HEARD_LOCAL_INFER_URL":
			return "http://100.64.0.9:8090"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	gotURL, configured := resolveLocalInferMonitorTarget(cfg)
	if !configured || gotURL != "http://100.64.0.9:8090" {
		t.Fatalf("resolveLocalInferMonitorTarget = (%q, %v), want (http://100.64.0.9:8090, true)", gotURL, configured)
	}
}

func TestColdStartValidatesAfterMergingDBRuntimeSettings(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Persist valid seed_asr API key & LLM credentials in SQLite runtime_settings.
	if _, err := store.SaveRuntimePipelineSettings(ctx, db.RuntimePipelineSettings{
		SeedASR: db.RuntimeSeedASRSettings{APIKey: "db-seed-key-1234"},
		LLM:     db.RuntimeLLMSettings{BaseURL: "https://api.example.com/v1", APIKey: "db-llm-key-5678"},
		ExplicitSet: map[string]bool{
			"seed_asr.api_key": true,
			"llm.base_url":     true,
			"llm.api_key":      true,
		},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("SaveRuntimePipelineSettings: %v", err)
	}

	// Static env specifies seed_asr + llm.model WITHOUT static keys/URLs (would fail static Validate).
	lookupEnv := func(k string) (string, bool) {
		switch k {
		case "HEARD_DATA_DIR":
			return dataDir, true
		case "HEARD_AUTH_TOKEN":
			return "tok", true
		case "HEARD_ASR_PROVIDER":
			return "seed_asr", true
		case "HEARD_LLM_MODEL":
			return "gemini-2.5-flash", true
		default:
			return "", false
		}
	}

	cfg, err := config.LoadLookupUnvalidated(nil, lookupEnv)
	if err != nil {
		t.Fatalf("LoadLookupUnvalidated: %v", err)
	}
	if err := cfg.ValidateBootstrap(); err != nil {
		t.Fatalf("ValidateBootstrap should pass before DB merge: %v", err)
	}

	mgr, err := httpapi.NewPipelineSettingsManager(httpapi.PipelineSettingsManagerConfig{
		Store:      store,
		BaseConfig: cfg,
	})
	if err != nil {
		t.Fatalf("NewPipelineSettingsManager: %v", err)
	}
	effCfg, err := mgr.LoadInitial(ctx)
	if err != nil {
		t.Fatalf("LoadInitial: %v", err)
	}
	if err := effCfg.Validate(); err != nil {
		t.Fatalf("merged effective config Validate should succeed: %v", err)
	}
	if effCfg.EffectiveSeedASRAPIKey() != "db-seed-key-1234" || effCfg.LLMAPIKey != "db-llm-key-5678" {
		t.Fatalf("unexpected merged keys: seed=%q llm=%q", effCfg.EffectiveSeedASRAPIKey(), effCfg.LLMAPIKey)
	}
}

func TestResolveVoiceprintPrefersUpdatedLocalInferURLOnHotSwap(t *testing.T) {
	ctx := t.Context()
	var oldHits, newHits atomic.Int32
	var gotNewAuth string

	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		oldHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer","voiceprint_model_id":"vp-old"}`))
	}))
	defer oldSrv.Close()

	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		newHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/audio/speaker-embeddings" {
			gotNewAuth = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"model_id":"vp-new","dim":2,"results":[{"speaker_label":"spk_0","status":"ok","speech_ms":3500,"quality_score":0.9,"vector":[0.6,0.8]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer","voiceprint_model_id":"vp-new"}`))
	}))
	defer newSrv.Close()

	// Monitor is still pointing at oldSrv before commit() calls Reconfigure.
	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:        oldSrv.URL,
		Configured: true,
	})
	mon.ProbeOnce(ctx)

	nextCfg := config.Config{
		ASRProvider:       "local_infer",
		LocalInferURL:     newSrv.URL,
		LocalInferAPIKey:  "new-li-secret",
		VoiceprintMode:    "auto",
		VoiceprintTimeout: 5 * time.Second,
	}
	vpResolved, err := resolveVoiceprint(ctx, nextCfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint: %v", err)
	}
	if !vpResolved.viaLocalInfer || vpResolved.extractor == nil {
		t.Fatalf("expected viaLocalInfer HTTPExtractor, got %+v", vpResolved)
	}
	if vpResolved.modelID != "" {
		t.Fatalf("modelID should NOT carry over stale vp-old from oldSrv, got %q", vpResolved.modelID)
	}
	st := vpResolved.extractor.Health(ctx)
	if !st.OK || st.ModelID != "vp-new" || newHits.Load() == 0 {
		t.Fatalf("new extractor did not hit newSrv: status=%+v newHits=%d oldHits=%d", st, newHits.Load(), oldHits.Load())
	}

	wavPath := filepath.Join(t.TempDir(), "slice.wav")
	if err := os.WriteFile(wavPath, []byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00"), 0o600); err != nil {
		t.Fatalf("write tiny wav: %v", err)
	}
	resp, err := vpResolved.extractor.Extract(ctx, []voiceprint.SliceInput{{SpeakerLabel: "spk_0", AudioPath: wavPath, SourceType: "manual_import"}})
	if err != nil {
		t.Fatalf("Extract on swapped extractor: %v", err)
	}
	if resp.ModelID != "vp-new" || gotNewAuth != "Bearer new-li-secret" {
		t.Fatalf("swapped Extract got model=%q auth=%q, want (vp-new, Bearer new-li-secret)", resp.ModelID, gotNewAuth)
	}
}

func TestResolveVoiceprintSameOriginDifferentPathDoesNotReuseStaleModelID(t *testing.T) {
	ctx := t.Context()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/old/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer","voiceprint_model_id":"vp-old"}`))
		case "/new/healthz":
			_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer","voiceprint_model_id":"vp-new"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxy.Close()

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:        proxy.URL + "/old",
		Configured: true,
	})
	if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "vp-old" {
		t.Fatalf("initial probe = %+v, want online vp-old", st)
	}

	nextCfg := config.Config{
		ASRProvider:       "local_infer",
		LocalInferURL:     proxy.URL + "/new",
		VoiceprintMode:    "auto",
		VoiceprintTimeout: 5 * time.Second,
	}
	vpResolved, err := resolveVoiceprint(ctx, nextCfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint: %v", err)
	}
	if vpResolved.modelID != "" {
		t.Fatalf("same-origin /old -> /new must NOT reuse stale vp-old modelID, got %q", vpResolved.modelID)
	}

	workerVP := buildWorkerVoiceprintConfig(nextCfg, vpResolved, voiceprint.MatchThresholds{}, mon)
	if workerVP.ModelIDFunc() != "" {
		t.Fatalf("new runtime ModelIDFunc must not read old /old monitor modelID, got %q", workerVP.ModelIDFunc())
	}
	if workerVP.Ready() {
		t.Fatal("new runtime Ready must be false while monitor still points at /old")
	}

	// Once monitor reconfigures and probes /new, new runtime picks up vp-new cleanly.
	mon.Reconfigure(proxy.URL+"/new", true)
	if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "vp-new" {
		t.Fatalf("reconfigured probe = %+v, want online vp-new", st)
	}
	if !workerVP.Ready() || workerVP.ModelIDFunc() != "vp-new" {
		t.Fatalf("expected Ready=true and modelID=vp-new after monitor switches to /new, got ready=%v model=%q",
			workerVP.Ready(), workerVP.ModelIDFunc())
	}
}

func TestInFlightVoiceprintJobSurvivesSwapToNewNodeWithDifferentModelID(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found in PATH")
	}

	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer store.Close()

	// Create a valid 5-second mono WAV asset so voiceprint slicing + extraction runs end-to-end.
	archiveRel := filepath.Join("archive", "2026", "12", "vp-flight.wav")
	archiveAbs := filepath.Join(dataDir, archiveRel)
	if err := os.MkdirAll(filepath.Dir(archiveAbs), 0o755); err != nil {
		t.Fatalf("mkdir archive: %v", err)
	}
	ffCmd := exec.CommandContext(ctx, "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=16000:duration=5",
		"-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", archiveAbs,
	)
	if out, err := ffCmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate wav: %v (%s)", err, string(out))
	}

	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var startOnce sync.Once

	nodeA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/audio/speaker-embeddings" {
			startOnce.Do(func() { close(startedCh) })
			<-releaseCh
			_, _ = w.Write([]byte(`{"model_id":"vp-a","dim":2,"results":[{"speaker_label":"spk_0","status":"ok","speech_ms":4500,"quality_score":0.9,"vector":[0.6,0.8]}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer","voiceprint_model_id":"vp-a"}`))
	}))
	defer nodeA.Close()

	nodeB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","service":"heard-local-infer","voiceprint_model_id":"vp-b"}`))
	}))
	defer nodeB.Close()

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:        nodeA.URL,
		Configured: true,
	})
	// Resolve BEFORE initial probe so vpResolvedA has modelID="" and relies on ModelIDFunc.
	cfgA := config.Config{
		DataDir:           dataDir,
		ASRProvider:       "local_infer",
		LocalInferURL:     nodeA.URL,
		VoiceprintMode:    "auto",
		VoiceprintTimeout: 10 * time.Second,
		PipelineWorkers:   1,
		PipelineLeaseTTL:  time.Minute,
	}
	vpResolvedA, err := resolveVoiceprint(ctx, cfgA, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint A: %v", err)
	}
	if vpResolvedA.modelID != "" {
		t.Fatalf("expected empty static modelID on vpResolvedA before probe, got %q", vpResolvedA.modelID)
	}
	// Now Node A comes online reporting vp-a.
	if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "vp-a" {
		t.Fatalf("probe nodeA = %+v", st)
	}

	worker, err := buildManagedPipelineWorker(cfgA, store, nil, vpResolvedA, voiceprint.MatchThresholds{}, config.ResolvedONNX{}, mon, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("buildManagedPipelineWorker: %v", err)
	}

	ts := "2026-12-27T02:00:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-vp-flight', '声纹热切测试', 'meeting', 'manual_import', ?, ?, 5000, 'a-vp-flight', 'done', ?, ?)
		`, ts, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, codec, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
			VALUES ('a-vp-flight', 's-vp-flight', 'primary', 'manual_import', 'mono_mixed', 'wav', 'sha-vp-flight', 160044, ?, '{}', ?, ?, 5000, ?)
		`, archiveRel, ts, ts, ts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-vp-flight', 'a-vp-flight', 0, 'spk_0', 'mixed', 0, 5000, '测试运行中声纹任务在节点热切换时不串模型。', 1.0, ?)
		`, ts); err != nil {
			return err
		}
		_, _, err := db.EnqueueVoiceprintJobTx(ctx, tx, "s-vp-flight", "a-vp-flight", "queued", ts)
		return err
	}); err != nil {
		t.Fatalf("seed voiceprint job: %v", err)
	}

	var jobErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		_, jobErr = worker.ProcessNext(ctx)
	})

	<-startedCh

	// While Node A's extraction is in flight, hot-swap monitor + worker runtime to Node B (vp-b).
	cfgB := cfgA
	cfgB.LocalInferURL = nodeB.URL
	vpResolvedB, err := resolveVoiceprint(ctx, cfgB, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint B: %v", err)
	}
	vpCfgB := buildWorkerVoiceprintConfig(cfgB, vpResolvedB, voiceprint.MatchThresholds{}, mon)
	mon.Reconfigure(nodeB.URL, true)
	if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "vp-b" {
		t.Fatalf("probe nodeB = %+v", st)
	}
	worker.SwapRuntime(pipeline.RuntimeProviders{
		SliceOnly:  true,
		Voiceprint: &vpCfgB,
	})

	// Release Node A's extraction; it must succeed cleanly against pinned vp-a!
	close(releaseCh)
	wg.Wait()
	if jobErr != nil {
		t.Fatalf("in-flight voiceprint job failed after swap to Node B: %v", jobErr)
	}

	var attemptModel, attemptStage string
	if err := store.Reader().QueryRowContext(ctx, `SELECT model_id, stage FROM voiceprint_attempts WHERE session_id = 's-vp-flight'`).Scan(&attemptModel, &attemptStage); err != nil {
		t.Fatalf("query voiceprint_attempts: %v", err)
	}
	if attemptModel != "vp-a" || attemptStage != "done" {
		t.Fatalf("voiceprint attempt = (%q, %q), want (vp-a, done)", attemptModel, attemptStage)
	}
}

func TestBuildServiceVoiceprintConfigUsesAtomicStatusFuncSnapshot(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dataDir, "heard.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	var model atomic.Value
	model.Store("model-a")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"service":"heard-local-infer","status":"ok","voiceprint_model_id":"` + model.Load().(string) + `","voiceprint_dim":256}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	mon := provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:        srv.URL,
		Configured: true,
		HTTPClient: srv.Client(),
		Logger:     slog.New(slog.DiscardHandler),
	})

	// Resolve BEFORE initial probe so vpResolved.modelID is empty and relies on StatusFunc.
	cfg := config.Config{
		DataDir:           dataDir,
		ASRProvider:       "local_infer",
		LocalInferURL:     srv.URL,
		VoiceprintMode:    "auto",
		VoiceprintTimeout: 5 * time.Second,
	}
	vpResolved, err := resolveVoiceprint(ctx, cfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint: %v", err)
	}
	svcCfg := buildServiceVoiceprintConfig(cfg, vpResolved, voiceprint.DefaultMatchThresholds(), mon)
	if svcCfg.StatusFunc == nil || svcCfg.EnabledFunc != nil || svcCfg.ModelIDFunc != nil {
		t.Fatalf("expected buildServiceVoiceprintConfig to wire single StatusFunc (StatusFunc=%v EnabledFunc=%v ModelIDFunc=%v)",
			svcCfg.StatusFunc != nil, svcCfg.EnabledFunc != nil, svcCfg.ModelIDFunc != nil)
	}

	if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "model-a" {
		t.Fatalf("probe model-a = %+v", st)
	}

	nowStr := "2026-12-27T04:00:00Z"
	if err := store.WriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, title, kind, source_type, started_at, ended_at, duration_ms, primary_asset_id, status, created_at, updated_at)
			VALUES ('s-prod-snap', 'Production Snapshot Test', 'meeting', 'manual_import', ?, ?, 10000, 'a-prod-snap', 'done', ?, ?)
		`, nowStr, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO audio_assets (id, session_id, role, source_type, channel_layout, sha256, byte_size, storage_path, meta_json, started_at, ended_at, duration_ms, created_at)
			VALUES ('a-prod-snap', 's-prod-snap', 'primary', 'manual_import', 'mono_mixed', 'sha-prod-snap', 1024, 'archive/a.ogg', '{}', ?, ?, 10000, ?)
		`, nowStr, nowStr, nowStr); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transcript_segments (session_id, asset_id, seq, speaker_label, channel, start_ms, end_ms, text, confidence, created_at)
			VALUES ('s-prod-snap', 'a-prod-snap', 0, 'spk_0', 'mixed', 0, 5000, '测试生产声纹快照一致性。', 1.0, ?)
		`, nowStr); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO voiceprint_attempts (session_id, model_id, stage, attempted_at)
			VALUES ('s-prod-snap', 'model-a', 'done', ?)
		`, nowStr)
		return err
	}); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	appSvc, err := service.New(store, nil, service.WithVoiceprint(svcCfg))
	if err != nil {
		t.Fatalf("service.New: %v", err)
	}

	outA, err := appSvc.TriggerVoiceprintBackfill(ctx, false)
	if err != nil {
		t.Fatalf("backfill while model-a active: %v", err)
	}
	if outA.ModelID != "model-a" || outA.EnqueuedCount != 0 {
		t.Fatalf("backfill(model-a) = %+v, want ModelID=model-a EnqueuedCount=0", outA)
	}

	// Disable voiceprint via UpdateVoiceprint, then probe model-b on the same URL.
	disabledCfg := cfg
	disabledCfg.VoiceprintMode = "disabled"
	disabledVP, err := resolveVoiceprint(ctx, disabledCfg, config.ResolvedONNX{}, mon)
	if err != nil {
		t.Fatalf("resolveVoiceprint disabled: %v", err)
	}
	appSvc.UpdateVoiceprint(buildServiceVoiceprintConfig(disabledCfg, disabledVP, voiceprint.DefaultMatchThresholds(), mon))

	model.Store("model-b")
	if st := mon.ProbeOnce(ctx); !st.Online || st.VoiceprintModelID != "model-b" {
		t.Fatalf("probe model-b = %+v", st)
	}

	if outB, err := appSvc.TriggerVoiceprintBackfill(ctx, false); !errors.Is(err, service.ErrConflict) {
		t.Fatalf("backfill after disable + model-b = (%+v, %v), want ErrConflict", outB, err)
	}
	var jobCnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE job_type = 'voiceprint'`).Scan(&jobCnt)
	if jobCnt != 0 {
		t.Fatalf("expected 0 voiceprint jobs enqueued, got %d", jobCnt)
	}
}
