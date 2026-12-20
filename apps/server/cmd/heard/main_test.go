package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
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
