package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/httpapi"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
	"github.com/tiaot33/heard/apps/server/internal/mcp"
	"github.com/tiaot33/heard/apps/server/internal/pipeline"
	"github.com/tiaot33/heard/apps/server/internal/provider"
	"github.com/tiaot33/heard/apps/server/internal/pullsync"
	"github.com/tiaot33/heard/apps/server/internal/service"
	"github.com/tiaot33/heard/apps/server/internal/voiceprint"
	"github.com/tiaot33/heard/apps/server/internal/web"
)

var (
	version                            = mcp.ServerVersion
	defaultLocalInferDiscoveryURL      = config.DefaultLocalInferLoopbackURL
	defaultLocalInferDiscoveryInterval = provider.DefaultLocalInferDiscoveryInterval
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.LookupEnv); err != nil {
		fmt.Fprintf(os.Stderr, "heard: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer, lookupEnv func(string) (string, bool)) error {
	serveArgs, showHelp, showVersion, err := parseServeArgs(args)
	if err != nil {
		return err
	}
	if showHelp {
		writeUsage(stdout)
		return nil
	}
	if showVersion {
		fmt.Fprintf(stdout, "heard %s\n", version)
		return nil
	}

	cfg, err := config.LoadLookupUnvalidated(serveArgs, lookupEnv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeUsage(stdout)
			return nil
		}
		return err
	}
	if err := cfg.ValidateBootstrap(); err != nil {
		return err
	}
	return runServeWithEnv(cfg, lookupEnv)
}

func parseServeArgs(args []string) (serveArgs []string, showHelp bool, showVersion bool, err error) {
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return nil, false, false, fmt.Errorf(
			"unknown subcommand %q: heard is a pure server daemon (run `heard [flags]` or `heard serve [flags]`); use the Web Console (GET /) or Streamable HTTP MCP (POST /mcp) instead",
			args[0],
		)
	}
	if len(args) == 1 {
		switch args[0] {
		case "-h", "--help", "-help":
			return nil, true, false, nil
		case "-v", "--version", "-version":
			return nil, false, true, nil
		}
	}
	return args, false, false, nil
}

func writeUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  heard [flags]")
	fmt.Fprintln(w, "  heard serve [flags]")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "heard is the personal voice memory server daemon.")
	fmt.Fprintln(w, "Use the Web Console (GET /) for human operations and Streamable HTTP MCP (POST /mcp) for AI assistants.")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Options:")
	fmt.Fprintln(w, "  -h, --help       Show this help message and exit")
	fmt.Fprintln(w, "  -v, --version    Print version and exit")
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Server flags:")
	config.WriteFlagDefaults(w)
}

func logStartupConfig(logger *slog.Logger, cfg config.Config) {
	if logger == nil {
		return
	}
	if cfg.ConfigFilePermissionsInsecure {
		logger.Warn("config file contains secrets with overly permissive permissions; tighten with chmod 600",
			"config_file", cfg.ConfigFile,
			"mode", fmt.Sprintf("%04o", cfg.ConfigFilePerm),
			"recommended_cmd", fmt.Sprintf("chmod 600 %s", cfg.ConfigFile),
		)
	}
}

type resolvedVoiceprint struct {
	enabled   bool
	mode      string
	modelID   string
	extractor voiceprint.Extractor
}

func (r resolvedVoiceprint) active() bool {
	return r.enabled && r.extractor != nil && strings.TrimSpace(r.modelID) != ""
}

func resolveVoiceprint(ctx context.Context, cfg config.Config, onnx config.ResolvedONNX) (resolvedVoiceprint, error) {
	mode := cfg.EffectiveVoiceprintMode(onnx)

	switch mode {
	case "disabled":
		return resolvedVoiceprint{mode: "disabled"}, nil
	case "cli":
		modelID := config.DeriveVoiceprintModelID(cfg.VoiceprintModelID, "", onnx.SpeakerModel)
		ext, err := voiceprint.NewCLIExtractor(voiceprint.CLIExtractorConfig{
			Bin:          onnx.Bin,
			ModelID:      modelID,
			ModelPath:    onnx.SpeakerModel,
			VADModelPath: onnx.VADModel,
			Threads:      onnx.Threads,
			Timeout:      cfg.VoiceprintTimeout,
		})
		if err != nil {
			return resolvedVoiceprint{}, err
		}
		return resolvedVoiceprint{
			enabled:   true,
			mode:      "cli",
			modelID:   modelID,
			extractor: ext,
		}, nil
	case "http":
		endpoint := strings.TrimSpace(cfg.VoiceprintEndpoint)
		ext, err := voiceprint.NewHTTPExtractor(voiceprint.HTTPExtractorConfig{
			Endpoint:  endpoint,
			ModelID:   cfg.VoiceprintModelID,
			FFmpegBin: cfg.FFmpegBin,
			Timeout:   cfg.VoiceprintTimeout,
		})
		if err != nil {
			return resolvedVoiceprint{}, err
		}
		modelID := strings.TrimSpace(cfg.VoiceprintModelID)
		if modelID == "" {
			probeCtx, cancel := context.WithTimeout(ctx, provider.DefaultLocalInferRemoteProbeTimeout)
			st := ext.Health(probeCtx)
			cancel()
			modelID = strings.TrimSpace(st.ModelID)
		}
		return resolvedVoiceprint{
			enabled:   true,
			mode:      "http",
			modelID:   modelID,
			extractor: ext,
		}, nil
	default:
		return resolvedVoiceprint{}, fmt.Errorf("unsupported voiceprint mode %q", mode)
	}
}

func buildLocalInferMonitor(cfg config.Config, logger *slog.Logger) *provider.LocalInferMonitor {
	if cfg.LocalInferConfigured() || cfg.EffectiveASRProvider() == "local_infer" {
		rootURL := cmp.Or(cfg.NormalizedLocalInferURL(), defaultLocalInferDiscoveryURL)
		return provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
			URL:          rootURL,
			Configured:   true,
			ProbeTimeout: provider.DefaultLocalInferRemoteProbeTimeout,
			PollInterval: defaultLocalInferDiscoveryInterval,
			Logger:       logger,
		})
	}
	if cfg.ShouldAutoDiscoverLocalInfer() {
		return provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
			URL:          defaultLocalInferDiscoveryURL,
			Configured:   false,
			ProbeTimeout: provider.DefaultLocalInferProbeTimeout,
			PollInterval: defaultLocalInferDiscoveryInterval,
			Logger:       logger,
		})
	}
	return nil
}

func buildServiceVoiceprintConfig(cfg config.Config, vpResolved resolvedVoiceprint, vpThresholds voiceprint.MatchThresholds) service.VoiceprintConfig {
	return service.VoiceprintConfig{
		Enabled:              vpResolved.active(),
		Mode:                 vpResolved.mode,
		ModelID:              vpResolved.modelID,
		Extractor:            vpResolved.extractor,
		Thresholds:           vpThresholds,
		MaxSamplesPerSpeaker: cfg.VoiceprintMaxSamplesPerSpeaker,
	}
}

func buildCapabilitiesSnapshot(cfg config.Config, monitor *provider.LocalInferMonitor, vpResolved resolvedVoiceprint, pauseStates ...db.RuntimeLocalInferPauseState) httpapi.Capabilities {
	var pauseState db.RuntimeLocalInferPauseState
	if len(pauseStates) > 0 {
		pauseState = pauseStates[0]
	}
	var li provider.LocalInferStatus
	var nodeStatus *httpapi.LocalInferNodeStatus
	if monitor != nil {
		li = monitor.Status()
		nodeStatus = httpapi.LocalInferNodeStatusFromStatus(li)
		httpapi.ApplyLocalInferPauseState(nodeStatus, pauseState)
	} else if pauseState.Paused {
		nodeStatus = &httpapi.LocalInferNodeStatus{
			Paused:      true,
			PausedAt:    pauseState.PausedAt,
			PauseReason: pauseState.Reason,
		}
	}
	effASR := cfg.EffectiveASRProvider()
	if effASR == "" && li.Active {
		effASR = "local_infer"
	}
	asrConfigured := effASR != "" && effASR != "disabled"
	return httpapi.Capabilities{
		Version:                 version,
		MaxUploadBytes:          cfg.MaxUploadBytes,
		Timezone:                cfg.ResolvedTimezone(),
		ASRConfigured:           asrConfigured,
		ASRBackend:              effASR,
		LocalInferActive:        li.Active,
		LocalInferOnline:        li.Online,
		LocalInfer:              nodeStatus,
		LLMConfigured:           cfg.LLMEnabled(),
		CorrectionEnabled:       cfg.CorrectionActive(),
		CorrectionAudioGrounded: cfg.CorrectionActive() && cfg.CorrectionAudioGrounded,
		CorrectionAudioMode:     cfg.EffectiveCorrectionAudioMode(),
		EmbeddingConfigured:     cfg.EmbeddingEnabled(),
		VoiceprintEnabled:       vpResolved.active(),
	}
}

func ensureServeLoopbackAuthToken(cfg *config.Config, lookupEnv func(string) (string, bool), logger *slog.Logger) error {
	if cfg == nil || cfg.AuthToken != "" {
		return nil
	}
	if !config.IsLoopbackListenAddr(cfg.ListenAddr) {
		return errors.New("HEARD_AUTH_TOKEN is required when listening on a non-loopback address")
	}
	token, tokenPath, created, err := config.EnsureLoopbackAuthToken(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("ensure loopback auth token: %w", err)
	}
	cfg.AuthToken = token
	if created {
		if logger != nil {
			logger.Info("generated loopback auth token", "token_file", tokenPath, "mode", "0600")
		}
		fmt.Fprintf(os.Stderr, "heard: generated loopback auth token (0600) at %s\nheard: Bearer token: %s\n", tokenPath, token)
	} else if logger != nil {
		logger.Info("loaded loopback auth token", "token_file", tokenPath)
	}

	// Only mirror into the platform user-level discovery directory when running with the
	// default data directory so isolated --data-dir / HEARD_DATA_DIR / YAML runs stay hermetic.
	if !cfg.DataDirExplicit {
		if mirrorDir, ok := config.UserLoopbackDataDir(lookupEnv); ok {
			mirrorPath, mirrored, mirrorErr := config.MirrorLoopbackAuthToken(token, cfg.DataDir, mirrorDir)
			if mirrorErr != nil {
				if logger != nil {
					logger.Warn("mirror loopback auth token to user discovery path failed",
						"mirror_dir", mirrorDir,
						"err", mirrorErr,
					)
				}
			} else if mirrored && logger != nil {
				logger.Info("mirrored loopback auth token for cross-directory discovery", "mirror_file", mirrorPath)
			}
		}
	}
	return nil
}

func wireLocalInferOnlineWake(
	ctx context.Context,
	monitor *provider.LocalInferMonitor,
	store *db.Store,
	wakeWorker func(),
	logger *slog.Logger,
) {
	if monitor == nil || store == nil {
		return
	}
	onOnline := func(st provider.LocalInferStatus) {
		wakeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if woken, wakeErr := store.WakeDeferredJobs(wakeCtx, time.Now().UTC()); wakeErr != nil {
			if logger != nil {
				logger.Warn("wake deferred jobs on local_infer online failed", "url", st.URL, "err", wakeErr)
			}
		} else if woken > 0 && logger != nil {
			logger.Info("woke deferred jobs after local_infer recovery", "url", st.URL, "woken_jobs", woken)
		}
		if wakeWorker != nil {
			wakeWorker()
		}
	}
	monitor.SetOnOnline(onOnline)
	if st := monitor.Status(); st.Online {
		onOnline(st)
	}
}

func runServe(cfg config.Config) error {
	return runServeWithEnv(cfg, os.LookupEnv)
}

func runServeWithEnv(cfg config.Config, lookupEnv func(string) (string, bool)) error {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logStartupConfig(logger, cfg)

	if err := ensureServeLoopbackAuthToken(&cfg, lookupEnv, logger); err != nil {
		return err
	}

	loc, err := cfg.Location()
	if err != nil {
		return fmt.Errorf("resolve server timezone: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := db.Open(ctx, cfg.DBPath())
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			logger.Error("close database failed", "err", closeErr)
		}
	}()

	settingsMgr, err := httpapi.NewPipelineSettingsManager(httpapi.PipelineSettingsManagerConfig{
		Store:      store,
		BaseConfig: cfg,
	})
	if err != nil {
		return fmt.Errorf("init pipeline settings manager: %w", err)
	}
	effCfg, err := settingsMgr.LoadInitial(ctx)
	if err != nil {
		return fmt.Errorf("load persisted pipeline settings: %w", err)
	}
	if err := effCfg.Validate(); err != nil {
		return fmt.Errorf("validate effective config: %w", err)
	}

	localInferMonitor := buildManagedLocalInferMonitor(effCfg, logger)
	settingsMgr.SetLocalInferMonitor(localInferMonitor)
	localInferOps, err := httpapi.NewLocalInferOpsManager(httpapi.LocalInferOpsManagerConfig{
		Store: store,
		ProbeImmediate: func(probeCtx context.Context) {
			if localInferMonitor != nil && localInferMonitor.Status().URL != "" {
				localInferMonitor.ProbeOnce(probeCtx)
			}
		},
		ResolveTarget: func() httpapi.LocalInferTarget {
			curCfg := settingsMgr.EffectiveConfig()
			configured := curCfg.LocalInferConfigured() || curCfg.EffectiveASRProvider() == "local_infer"
			var monSt provider.LocalInferStatus
			if localInferMonitor != nil {
				monSt = localInferMonitor.Status()
			}
			active := monSt.Active || configured
			targetURL := strings.TrimSpace(monSt.URL)
			if targetURL == "" && configured {
				targetURL = cmp.Or(curCfg.NormalizedLocalInferURL(), defaultLocalInferDiscoveryURL)
			}
			return httpapi.LocalInferTarget{
				URL:        targetURL,
				APIKey:     strings.TrimSpace(curCfg.LocalInferAPIKey),
				Active:     active,
				Configured: configured,
			}
		},
	})
	if err != nil {
		return fmt.Errorf("init local_infer ops manager: %w", err)
	}
	if _, err := localInferOps.LoadInitial(ctx); err != nil {
		return fmt.Errorf("load persisted local_infer pause state: %w", err)
	}
	settingsMgr.SetLocalInferOps(localInferOps)
	if localInferMonitor.Status().URL != "" {
		localInferMonitor.ProbeOnce(ctx)
	}

	ingestSvc, err := ingest.NewService(
		store,
		effCfg.ArchiveDir(),
		logger,
		ingest.WithFFmpegBin(effCfg.FFmpegBin),
		ingest.WithLocation(loc),
		ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
			Enabled:           effCfg.VADEnabled(),
			MinDuration:       effCfg.VADMinDuration,
			MinSpeechDuration: effCfg.VADMinSpeechDuration,
		}),
	)
	if err != nil {
		return fmt.Errorf("init ingest service: %w", err)
	}
	ingestSvc.SweepStaleTempFiles()

	watcher, err := ingest.NewWatcher(effCfg.InboxDir, effCfg.InboxPollInterval, ingestSvc, logger)
	if err != nil {
		return fmt.Errorf("init inbox watcher: %w", err)
	}
	watcher.SetLocation(loc)
	watcher.RecoverProcessing(ctx)

	emb, err := buildEmbeddingProvider(effCfg)
	if err != nil {
		return fmt.Errorf("init embedding provider: %w", err)
	}

	resolvedONNX := effCfg.ResolveONNX()
	vpResolved, err := resolveVoiceprint(ctx, effCfg, resolvedONNX)
	if err != nil {
		return fmt.Errorf("init voiceprint extractor: %w", err)
	}
	var currentVP atomic.Pointer[resolvedVoiceprint]
	currentVP.Store(&vpResolved)
	vpThresholds := voiceprint.MatchThresholds{
		HighThreshold: effCfg.VoiceprintHighThreshold,
		LowThreshold:  effCfg.VoiceprintLowThreshold,
		MinMargin:     effCfg.VoiceprintMargin,
		AutoBindSelf:  effCfg.VoiceprintAutoBindSelf,
		TopK:          voiceprint.DefaultTopK,
	}

	initialDigestLLM, initialRelistenLLM, err := buildServiceLLMs(effCfg)
	if err != nil {
		return fmt.Errorf("init service LLM providers: %w", err)
	}

	appSvc, err := service.New(
		store,
		emb,
		service.WithLocation(loc),
		service.WithDataDir(effCfg.DataDir),
		service.WithFFmpegBin(effCfg.FFmpegBin),
		service.WithLLM(initialDigestLLM, initialRelistenLLM),
		service.WithStorageOps(service.StorageOpsConfig{
			ArchiveDir:      effCfg.ArchiveDir(),
			BackupDir:       effCfg.BackupDir(),
			BackupKeepCount: effCfg.StorageBackupKeepCount,
		}),
		service.WithVoiceprint(buildServiceVoiceprintConfig(effCfg, vpResolved, vpThresholds)),
		service.WithRuntimeStatus(func() service.PipelineRuntimeStatus {
			curCfg := settingsMgr.EffectiveConfig()
			caps := buildCapabilitiesSnapshot(curCfg, localInferMonitor, *currentVP.Load(), localInferOps.PauseState())
			return service.PipelineRuntimeStatus{
				ASRConfigured:           caps.ASRConfigured,
				ASRBackend:              caps.ASRBackend,
				LocalInferActive:        caps.LocalInferActive,
				LocalInferOnline:        caps.LocalInferOnline,
				LLMConfigured:           caps.LLMConfigured,
				CorrectionEnabled:       caps.CorrectionEnabled,
				CorrectionAudioGrounded: caps.CorrectionAudioGrounded,
				CorrectionAudioMode:     caps.CorrectionAudioMode,
				EmbeddingConfigured:     caps.EmbeddingConfigured,
				VoiceprintEnabled:       caps.VoiceprintEnabled,
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("init app service: %w", err)
	}

	pipelineWorker, err := buildManagedPipelineWorkerWithPause(effCfg, store, emb, vpResolved, vpThresholds, resolvedONNX, localInferMonitor, localInferOps.IsPaused, appSvc, logger)
	if err != nil {
		return fmt.Errorf("init pipeline worker: %w", err)
	}
	localInferOps.SetWakeWorker(pipelineWorker.Wake)
	localInferOps.SetAbortInFlight(pipelineWorker.AbortLocalInferTranscribeJobs)

	settingsMgr.SetApplyHook(func(nextCfg config.Config) (func(), error) {
		nextEmb, err := buildEmbeddingProvider(nextCfg)
		if err != nil {
			return nil, fmt.Errorf("init embedding provider: %w", err)
		}
		nextVP, err := resolveVoiceprint(ctx, nextCfg, resolvedONNX)
		if err != nil {
			return nil, fmt.Errorf("init voiceprint extractor: %w", err)
		}
		nextWorkerVP := buildWorkerVoiceprintConfig(nextCfg, nextVP, vpThresholds)
		nextSvcVP := buildServiceVoiceprintConfig(nextCfg, nextVP, vpThresholds)

		rp, monURL, monConfigured, err := buildRuntimeProvidersWithPause(nextCfg, resolvedONNX, localInferMonitor, localInferOps.IsPaused)
		if err != nil {
			return nil, err
		}
		rp.Embedding = nextEmb
		rp.ReplaceEmbedding = true
		rp.Voiceprint = &nextWorkerVP

		nextDigestLLM, nextRelistenLLM := extractServiceLLMs(rp)

		return func() {
			localInferMonitor.Reconfigure(monURL, monConfigured)
			currentVP.Store(&nextVP)
			appSvc.UpdateVoiceprint(nextSvcVP)
			appSvc.UpdateEmbedder(nextEmb)
			appSvc.UpdateLLM(nextDigestLLM, nextRelistenLLM)
			pipelineWorker.SwapRuntime(rp)
			if monURL != "" {
				go func() {
					probeCtx, cancel := context.WithTimeout(ctx, provider.DefaultLocalInferRemoteProbeTimeout)
					defer cancel()
					localInferMonitor.ProbeOnce(probeCtx)
				}()
			}
			wakeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if woken, wakeErr := store.WakeDeferredJobs(wakeCtx, time.Now().UTC()); wakeErr != nil {
				logger.Warn("wake deferred jobs after pipeline settings update failed", "err", wakeErr)
			} else if woken > 0 {
				logger.Info("woke deferred jobs after pipeline settings update", "woken_jobs", woken)
			}
			pipelineWorker.Wake()
		}, nil
	})

	wireLocalInferOnlineWake(ctx, localInferMonitor, store, pipelineWorker.Wake, logger)

	pullMgr, err := buildPullSyncManager(effCfg, store, ingestSvc, loc, logger)
	if err != nil {
		return fmt.Errorf("init pullsync manager: %w", err)
	}
	pullScheduler := pullMgr.Scheduler()

	retentionSched := service.NewRetentionScheduler(appSvc, effCfg.ArchiveDir(), logger)

	webHandler, err := web.New(web.Config{
		Service:    appSvc,
		ArchiveDir: effCfg.ArchiveDir(),
		AuthToken:  effCfg.AuthToken,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("init web UI handler: %w", err)
	}

	listener, err := net.Listen("tcp", effCfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", effCfg.ListenAddr, err)
	}

	var handlerOpts = []httpapi.HandlerOption{
		httpapi.WithService(appSvc),
		httpapi.WithPullSync(pullMgr),
		httpapi.WithPipelineSettings(settingsMgr),
		httpapi.WithLocalInferOps(localInferOps),
		httpapi.WithInboxDir(effCfg.InboxDir),
		httpapi.WithWebHandler(webHandler),
		httpapi.WithCapabilities(func() httpapi.Capabilities {
			return buildCapabilitiesSnapshot(settingsMgr.EffectiveConfig(), localInferMonitor, *currentVP.Load(), localInferOps.PauseState())
		}),
		httpapi.WithLocalInferProbe(func(probeCtx context.Context) {
			if localInferMonitor != nil {
				st := localInferMonitor.Status()
				if st.URL != "" && (st.LastCheckedAt.IsZero() || time.Since(st.LastCheckedAt) >= 200*time.Millisecond) {
					localInferMonitor.ProbeOnce(probeCtx)
				}
			}
		}),
	}
	if pipelineWorker != nil {
		handlerOpts = append(handlerOpts,
			httpapi.WithJobsWake(pipelineWorker.Wake),
			httpapi.WithJobsCancel(func(leases ...db.CancelledJobLease) {
				pipelineWorker.CancelJobLeases(leases...)
			}),
		)
	}
	handler := httpapi.NewHandler(
		ingestSvc,
		effCfg.AuthToken,
		effCfg.MaxUploadBytes,
		logger,
		handlerOpts...,
	)
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Keep WriteTimeout 0 so slow streaming uploads and SSE MCP streams are not cut off; writeJSON sets per-response deadlines.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		localInferMonitor.Run(ctx)
	})
	wg.Go(func() {
		watcher.Run(ctx)
	})
	wg.Go(func() {
		appSvc.RunUsageRetention(ctx, db.DefaultUsageRetentionDays, 24*time.Hour, logger)
	})
	wg.Go(func() {
		appSvc.RunModelsDevPricingSync(ctx, service.DefaultModelsDevSyncInterval, logger)
	})
	wg.Go(func() {
		retentionSched.Run(ctx)
	})
	if pipelineWorker != nil {
		curCfg := settingsMgr.EffectiveConfig()
		caps := buildCapabilitiesSnapshot(curCfg, localInferMonitor, vpResolved, localInferOps.PauseState())
		logger.Info("pipeline worker enabled",
			"asr_backend", cmp.Or(caps.ASRBackend, "none"),
			"asr_configured", caps.ASRConfigured,
			"local_infer_active", caps.LocalInferActive,
			"local_infer_online", caps.LocalInferOnline,
			"local_infer_paused", localInferOps.IsPaused(),
			"vad_mode", curCfg.VADMode,
			"workers", curCfg.PipelineWorkers,
			"embedding_enabled", caps.EmbeddingConfigured,
			"llm_enabled", caps.LLMConfigured,
			"correction_enabled", caps.CorrectionEnabled,
			"correction_audio_grounded", curCfg.CorrectionAudioGrounded,
			"correction_audio_mode", curCfg.EffectiveCorrectionAudioMode(),
			"voiceprint_enabled", caps.VoiceprintEnabled,
			"voiceprint_mode", vpResolved.mode,
			"voiceprint_model_id", vpResolved.modelID,
		)
		wg.Go(func() {
			pipelineWorker.Run(ctx)
		})
	}
	if pullScheduler != nil {
		logger.Info("pullsync scheduler enabled",
			"plaud_enabled", cfg.PlaudEnabled,
			"plaud_poll_interval", cfg.PlaudPollInterval.String(),
			"anker_lark_enabled", cfg.AnkerLarkEnabled,
			"anker_lark_filter_mode", cfg.AnkerLarkFilterMode,
			"anker_lark_poll_interval", cfg.AnkerLarkPollInterval.String(),
		)
		wg.Go(func() {
			pullScheduler.Run(ctx)
		})
	}
	if cfg.StoragePruneNoiseAfterDays > 0 || cfg.StoragePruneDuplicatesAfterDays > 0 || cfg.StorageBackupIntervalHours > 0 {
		maintCfg := service.StorageMaintenanceConfig{
			ArchiveDir:              cfg.ArchiveDir(),
			PruneNoiseAfterDays:     cfg.StoragePruneNoiseAfterDays,
			PruneDuplicatesAfterDay: cfg.StoragePruneDuplicatesAfterDays,
			BackupDir:               cfg.BackupDir(),
			BackupInterval:          time.Duration(cfg.StorageBackupIntervalHours) * time.Hour,
			BackupKeepCount:         cfg.StorageBackupKeepCount,
			Logger:                  logger,
		}
		logger.Info("storage maintenance scheduler enabled",
			"prune_noise_after_days", cfg.StoragePruneNoiseAfterDays,
			"prune_duplicates_after_days", cfg.StoragePruneDuplicatesAfterDays,
			"backup_interval_hours", cfg.StorageBackupIntervalHours,
			"backup_keep_count", cfg.StorageBackupKeepCount,
			"backup_dir", cfg.BackupDir(),
		)
		wg.Go(func() {
			appSvc.RunStorageMaintenance(ctx, maintCfg)
		})
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("heard server listening",
			"addr", listener.Addr().String(),
			"listen_addr", cfg.ListenAddr,
			"timezone", cfg.ResolvedTimezone(),
			"config_file", cmp.Or(cfg.ConfigFile, "none"),
			"data_dir", cfg.DataDir,
			"inbox_dir", cfg.InboxDir,
		)
		if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	var runErr error
	select {
	case <-ctx.Done():
		logger.Info("shutting down heard server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
			_ = server.Close()
			runErr = fmt.Errorf("shutdown http server: %w", shutdownErr)
		}
		handler.Wait(2 * time.Second)
		if serveErr := <-errCh; serveErr != nil && runErr == nil {
			runErr = serveErr
		}
	case serveErr := <-errCh:
		stop()
		runErr = serveErr
	}

	wg.Wait()
	return runErr
}

func buildEmbeddingProvider(cfg config.Config) (provider.EmbeddingProvider, error) {
	if !cfg.EmbeddingEnabled() {
		return nil, nil
	}
	return provider.NewEmbeddingClient(provider.EmbeddingClientConfig{
		Provider: cfg.EffectiveEmbeddingProvider(),
		BaseURL:  cfg.EffectiveEmbeddingBaseURL(),
		APIKey:   cfg.EffectiveEmbeddingAPIKey(),
		Model:    cfg.EmbeddingModel,
	})
}

func buildLLMProviderConfig(cfg config.Config) provider.LLMClientConfig {
	temp := cfg.EffectiveLLMTemperature()
	topP := cfg.EffectiveLLMTopP()
	seed := cfg.EffectiveLLMSeed()
	return provider.LLMClientConfig{
		Provider:            cfg.EffectiveLLMProvider(),
		BaseURL:             strings.TrimSpace(cfg.LLMBaseURL),
		APIKey:              strings.TrimSpace(cfg.LLMAPIKey),
		Model:               strings.TrimSpace(cfg.LLMModel),
		ReasoningEffort:     cfg.EffectiveLLMReasoningEffort(),
		Temperature:         temp.FloatPtr(),
		OmitTemperature:     temp.Set && temp.Omit,
		TopP:                topP.FloatPtr(),
		MaxCompletionTokens: cfg.EffectiveLLMMaxCompletionTokens(),
		MaxTokens:           cfg.EffectiveLLMMaxTokens(),
		Seed:                seed.IntPtr(),
		Timeout:             cfg.EffectiveLLMTimeout(),
	}
}

func buildCorrectionProviderConfig(cfg config.Config) provider.LLMClientConfig {
	temp := cfg.EffectiveCorrectionTemperature()
	topP := cfg.EffectiveCorrectionTopP()
	seed := cfg.EffectiveCorrectionSeed()
	return provider.LLMClientConfig{
		Provider:            cfg.EffectiveCorrectionProvider(),
		BaseURL:             cfg.EffectiveCorrectionBaseURL(),
		APIKey:              cfg.EffectiveCorrectionAPIKey(),
		Model:               cfg.EffectiveCorrectionModel(),
		ReasoningEffort:     cfg.EffectiveCorrectionReasoningEffort(),
		Temperature:         temp.FloatPtr(),
		OmitTemperature:     temp.Set && temp.Omit,
		TopP:                topP.FloatPtr(),
		MaxCompletionTokens: cfg.EffectiveCorrectionMaxCompletionTokens(),
		MaxTokens:           cfg.EffectiveCorrectionMaxTokens(),
		Seed:                seed.IntPtr(),
		Timeout:             cfg.EffectiveCorrectionTimeout(),
	}
}

func equalFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func sameLLMProviderConfig(a, b provider.LLMClientConfig) bool {
	return provider.NormalizeCloudProvider(a.Provider) == provider.NormalizeCloudProvider(b.Provider) &&
		a.BaseURL == b.BaseURL &&
		a.APIKey == b.APIKey &&
		a.Model == b.Model &&
		a.ReasoningEffort == b.ReasoningEffort &&
		a.OmitTemperature == b.OmitTemperature &&
		equalFloatPtr(a.Temperature, b.Temperature) &&
		equalFloatPtr(a.TopP, b.TopP) &&
		a.MaxCompletionTokens == b.MaxCompletionTokens &&
		a.MaxTokens == b.MaxTokens &&
		equalIntPtr(a.Seed, b.Seed) &&
		a.Timeout == b.Timeout
}

func buildPipelineWorker(cfg config.Config, store *db.Store, emb provider.EmbeddingProvider, logger *slog.Logger) (*pipeline.Worker, error) {
	resolvedONNX := cfg.ResolveONNX()
	var monitor *provider.LocalInferMonitor
	if cfg.LocalInferConfigured() || cfg.EffectiveASRProvider() == "local_infer" {
		monitor = buildLocalInferMonitor(cfg, logger)
	}
	vpResolved, err := resolveVoiceprint(context.Background(), cfg, resolvedONNX)
	if err != nil {
		return nil, err
	}
	vpThresholds := voiceprint.MatchThresholds{
		HighThreshold: cfg.VoiceprintHighThreshold,
		LowThreshold:  cfg.VoiceprintLowThreshold,
		MinMargin:     cfg.VoiceprintMargin,
		AutoBindSelf:  cfg.VoiceprintAutoBindSelf,
		TopK:          voiceprint.DefaultTopK,
	}
	return buildPipelineWorkerWithDeps(cfg, store, emb, vpResolved, vpThresholds, resolvedONNX, monitor, logger)
}

func resolveLocalInferMonitorTarget(cfg config.Config) (rootURL string, configured bool) {
	if cfg.EffectiveASRProvider() == "local_infer" || cfg.LocalInferConfigured() {
		return cmp.Or(cfg.NormalizedLocalInferURL(), defaultLocalInferDiscoveryURL), true
	}
	if cfg.ShouldAutoDiscoverLocalInfer() {
		return defaultLocalInferDiscoveryURL, false
	}
	return "", false
}

func buildManagedLocalInferMonitor(cfg config.Config, logger *slog.Logger) *provider.LocalInferMonitor {
	rootURL, configured := resolveLocalInferMonitorTarget(cfg)
	timeout := provider.DefaultLocalInferProbeTimeout
	if configured || rootURL != defaultLocalInferDiscoveryURL {
		timeout = provider.DefaultLocalInferRemoteProbeTimeout
	}
	return provider.NewLocalInferMonitor(provider.LocalInferMonitorConfig{
		URL:          rootURL,
		Configured:   configured,
		ProbeTimeout: timeout,
		PollInterval: defaultLocalInferDiscoveryInterval,
		Logger:       logger,
	})
}

func buildPipelineVADConfig(cfg config.Config, resolvedONNX config.ResolvedONNX) pipeline.VADConfig {
	var overrides map[string]pipeline.VADSourceOverride
	if len(cfg.VADSourceOverrides) > 0 {
		overrides = make(map[string]pipeline.VADSourceOverride, len(cfg.VADSourceOverrides))
		for k, ov := range cfg.VADSourceOverrides {
			overrides[k] = pipeline.VADSourceOverride{
				MinGap:             ov.MinGap,
				MaxEpisodeDuration: ov.MaxEpisodeDuration,
				MinSpeechDuration:  ov.MinSpeechDuration,
			}
		}
	}
	return pipeline.VADConfig{
		Mode:                     cfg.VADMode,
		SileroBin:                resolvedONNX.Bin,
		SileroModel:              resolvedONNX.VADModel,
		SileroThreshold:          cfg.VADSileroThreshold,
		ONNXThreads:              resolvedONNX.Threads,
		MinGap:                   cfg.VADMinGap,
		MaxEpisodeDuration:       cfg.VADMaxEpisodeDuration,
		MinSpeechDuration:        cfg.VADMinSpeechDuration,
		Padding:                  cfg.VADPadding,
		FFmpegNoiseDB:            cfg.VADFFmpegNoiseDB,
		NearfieldFilterSources:   cfg.VADNearfieldFilterSources,
		NearfieldConfigured:      true,
		NearfieldAbsDB:           cfg.VADNearfieldAbsDB,
		NearfieldSNRDB:           cfg.VADNearfieldSNRDB,
		NearfieldMinLoudDuration: cfg.VADNearfieldMinLoudDuration,
		NearfieldWindow:          cfg.VADNearfieldWindow,
		NearfieldNoiseWindow:     cfg.VADNearfieldNoiseWindow,
		SourceOverrides:          overrides,
	}
}

func buildServiceLLMs(cfg config.Config) (provider.DigestProvider, provider.AudioRelistener, error) {
	var (
		llmClient provider.LLMClient
		llmCfg    provider.LLMClientConfig
		digestLLM provider.DigestProvider
		err       error
	)
	if cfg.LLMEnabled() {
		llmCfg = buildLLMProviderConfig(cfg)
		llmClient, err = provider.NewLLMClient(llmCfg)
		if err != nil {
			return nil, nil, err
		}
		digestLLM = llmClient
	}
	var relistenLLM provider.AudioRelistener
	if cfg.CorrectionActive() && cfg.CorrectionAudioGrounded {
		corrCfg := buildCorrectionProviderConfig(cfg)
		if llmClient != nil && sameLLMProviderConfig(llmCfg, corrCfg) {
			relistenLLM = llmClient
		} else {
			relistenLLM, err = provider.NewLLMClient(corrCfg)
			if err != nil {
				return nil, nil, fmt.Errorf("init relisten multimodal LLM: %w", err)
			}
		}
	}
	return digestLLM, relistenLLM, nil
}

func extractServiceLLMs(rp pipeline.RuntimeProviders) (provider.DigestProvider, provider.AudioRelistener) {
	var digestLLM provider.DigestProvider
	if d, ok := rp.LLM.(provider.DigestProvider); ok {
		digestLLM = d
	}
	var relistenLLM provider.AudioRelistener
	if rp.CorrectionAudioGrounded {
		if r, ok := rp.Corrector.(provider.AudioRelistener); ok {
			relistenLLM = r
		}
	}
	return digestLLM, relistenLLM
}

func buildRuntimeProviders(
	cfg config.Config,
	resolvedONNX config.ResolvedONNX,
	localInferMonitor *provider.LocalInferMonitor,
) (pipeline.RuntimeProviders, string, bool, error) {
	return buildRuntimeProvidersWithPause(cfg, resolvedONNX, localInferMonitor, nil)
}

func buildLocalInferASRReady(localInferMonitor *provider.LocalInferMonitor, isPaused func() bool) func() bool {
	if localInferMonitor == nil && isPaused == nil {
		return nil
	}
	return func() bool {
		if isPaused != nil && isPaused() {
			return false
		}
		if localInferMonitor != nil {
			return localInferMonitor.IsOnline()
		}
		return true
	}
}

func buildRuntimeProvidersWithPause(
	cfg config.Config,
	resolvedONNX config.ResolvedONNX,
	localInferMonitor *provider.LocalInferMonitor,
	isLocalInferPaused func() bool,
) (pipeline.RuntimeProviders, string, bool, error) {
	vadCfg := buildPipelineVADConfig(cfg, resolvedONNX)

	var (
		llmClient provider.LLMClient
		llmCfg    provider.LLMClientConfig
		llm       provider.LLMProvider
		err       error
	)
	if cfg.LLMEnabled() {
		llmCfg = buildLLMProviderConfig(cfg)
		llmClient, err = provider.NewLLMClient(llmCfg)
		if err != nil {
			return pipeline.RuntimeProviders{}, "", false, err
		}
		llm = llmClient
	}

	var corrector provider.TranscriptCorrector
	if cfg.CorrectionActive() {
		corrCfg := buildCorrectionProviderConfig(cfg)
		if llmClient != nil && sameLLMProviderConfig(llmCfg, corrCfg) {
			corrector = llmClient
		} else {
			corrector, err = provider.NewLLMClient(corrCfg)
			if err != nil {
				return pipeline.RuntimeProviders{}, "", false, fmt.Errorf("init transcript corrector: %w", err)
			}
		}
	}

	monURL, monConfigured := resolveLocalInferMonitorTarget(cfg)
	effASR := cfg.EffectiveASRProvider()
	autoDiscoverLocalInfer := effASR == "" && monURL != ""

	rp := pipeline.RuntimeProviders{
		LLM:                     llm,
		Corrector:               corrector,
		CorrectionAudioGrounded: cfg.CorrectionAudioGrounded,
		CorrectionAudioMode:     cfg.EffectiveCorrectionAudioMode(),
		VAD:                     vadCfg,
	}

	if (effASR == "" && !autoDiscoverLocalInfer) || effASR == "disabled" {
		rp.SliceOnly = true
		return rp, monURL, monConfigured, nil
	}

	switch {
	case effASR == "local_infer" || autoDiscoverLocalInfer:
		rootURL := cmp.Or(monURL, defaultLocalInferDiscoveryURL)
		asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
			ProviderName:     "local_infer",
			BaseURL:          rootURL + "/v1",
			APIKey:           cfg.LocalInferAPIKey,
			AllowEmptyAPIKey: true,
			Model:            cmp.Or(cfg.ASRModel, config.DefaultLocalInferModel),
			Language:         cfg.ASRLanguage,
			ResponseFormat:   cfg.ASRResponseFormat,
			AlwaysDiarize:    true,
			Timeout:          cfg.EffectiveLocalInferASRTimeout(),
		})
		if err != nil {
			return pipeline.RuntimeProviders{}, "", false, err
		}
		rp.ASRProviderName = "local_infer"
		rp.ASR = asr
		rp.SerializeDualTrack = true
		maxWin := cfg.EffectiveLocalInferMaxWindow()
		rp.DualTrackMaxWindow = maxWin
		rp.SingleTrackMaxWindow = maxWin
		rp.ASRReady = buildLocalInferASRReady(localInferMonitor, isLocalInferPaused)
	case effASR == "openai_compat":
		asr, err := provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
			BaseURL:        cfg.ASRBaseURL,
			APIKey:         cfg.ASRAPIKey,
			Model:          cfg.ASRModel,
			Language:       cfg.ASRLanguage,
			ResponseFormat: cfg.ASRResponseFormat,
			Timeout:        cfg.ASRTimeout,
		})
		if err != nil {
			return pipeline.RuntimeProviders{}, "", false, err
		}
		rp.ASRProviderName = "openai_compat"
		rp.ASR = asr
	case effASR == "deepgram":
		asr, err := provider.NewDeepgramASR(provider.DeepgramASRConfig{
			BaseURL:  cfg.ASRBaseURL,
			APIKey:   cfg.ASRAPIKey,
			Model:    cfg.ASRModel,
			Language: cfg.ASRLanguage,
		})
		if err != nil {
			return pipeline.RuntimeProviders{}, "", false, err
		}
		rp.ASRProviderName = "deepgram"
		rp.ASR = asr
	case effASR == "seed_asr":
		asr, err := provider.NewSeedASR(provider.SeedASRConfig{
			BaseURL:    cfg.EffectiveSeedASRBaseURL(),
			APIKey:     cfg.EffectiveSeedASRAPIKey(),
			ResourceID: cfg.EffectiveSeedASRResourceID(),
			Timeout:    cfg.EffectiveSeedASRTimeout(),
			FFmpegBin:  cfg.FFmpegBin,
		})
		if err != nil {
			return pipeline.RuntimeProviders{}, "", false, err
		}
		rp.ASRProviderName = "seed_asr"
		rp.ASR = asr
		rp.DualTrackMaxWindow = provider.SeedASRMaxWindowDuration
		rp.SingleTrackMaxWindow = provider.SeedASRMaxWindowDuration
		rp.ASRMaxRawBytes = provider.SeedASRMaxRawAudioBytes
	default:
		return pipeline.RuntimeProviders{}, "", false, fmt.Errorf("unsupported ASR provider %q", effASR)
	}
	return rp, monURL, monConfigured, nil
}

func buildWorkerVoiceprintConfig(
	cfg config.Config,
	vpResolved resolvedVoiceprint,
	vpThresholds voiceprint.MatchThresholds,
) pipeline.VoiceprintConfig {
	return pipeline.VoiceprintConfig{
		Enabled:              vpResolved.active(),
		ModelID:              vpResolved.modelID,
		Extractor:            vpResolved.extractor,
		Thresholds:           vpThresholds,
		MaxSamplesPerSpeaker: cfg.VoiceprintMaxSamplesPerSpeaker,
		Timeout:              cfg.VoiceprintTimeout,
	}
}

func buildManagedPipelineWorker(
	cfg config.Config,
	store *db.Store,
	emb provider.EmbeddingProvider,
	vpResolved resolvedVoiceprint,
	vpThresholds voiceprint.MatchThresholds,
	resolvedONNX config.ResolvedONNX,
	localInferMonitor *provider.LocalInferMonitor,
	appSvc *service.Service,
	logger *slog.Logger,
) (*pipeline.Worker, error) {
	return buildManagedPipelineWorkerWithPause(cfg, store, emb, vpResolved, vpThresholds, resolvedONNX, localInferMonitor, nil, appSvc, logger)
}

func buildManagedPipelineWorkerWithPause(
	cfg config.Config,
	store *db.Store,
	emb provider.EmbeddingProvider,
	vpResolved resolvedVoiceprint,
	vpThresholds voiceprint.MatchThresholds,
	resolvedONNX config.ResolvedONNX,
	localInferMonitor *provider.LocalInferMonitor,
	isLocalInferPaused func() bool,
	appSvc *service.Service,
	logger *slog.Logger,
) (*pipeline.Worker, error) {
	vpCfg := buildWorkerVoiceprintConfig(cfg, vpResolved, vpThresholds)

	rp, _, _, err := buildRuntimeProvidersWithPause(cfg, resolvedONNX, localInferMonitor, isLocalInferPaused)
	if err != nil {
		return nil, err
	}
	var (
		usageRec pipeline.UsageRecorder
		budget   pipeline.BudgetGuard
	)
	if appSvc != nil {
		usageRec = appSvc
		budget = appSvc
	}
	return pipeline.NewWorker(pipeline.WorkerConfig{
		Store:                     store,
		DataDir:                   cfg.DataDir,
		SliceOnly:                 rp.SliceOnly,
		AllowIdle:                 true,
		ASRProviderName:           rp.ASRProviderName,
		ASR:                       rp.ASR,
		ASRReady:                  rp.ASRReady,
		SliceReady:                rp.SliceReady,
		SerializeDualTrack:        rp.SerializeDualTrack,
		DualTrackMaxWindow:        rp.DualTrackMaxWindow,
		SingleTrackMaxWindow:      rp.SingleTrackMaxWindow,
		ASRMaxRawBytes:            rp.ASRMaxRawBytes,
		Embedding:                 emb,
		LLM:                       rp.LLM,
		Corrector:                 rp.Corrector,
		CorrectionMaxWindowTokens: cfg.CorrectionMaxWindowTokens,
		CorrectionAudioGrounded:   rp.CorrectionAudioGrounded,
		CorrectionAudioMode:       rp.CorrectionAudioMode,
		ASRLanguage:               cfg.ASRLanguage,
		FFmpegBin:                 cfg.FFmpegBin,
		VAD:                       rp.VAD,
		Voiceprint:                vpCfg,
		ShortEpisodeMaxDuration:   cfg.ShortEpisodeMaxDuration,
		Workers:                   cfg.PipelineWorkers,
		LeaseTTL:                  cfg.PipelineLeaseTTL,
		PollInterval:              cfg.PipelinePollInterval,
		UsageRecorder:             usageRec,
		BudgetGuard:               budget,
		Logger:                    logger,
	})
}

func buildPipelineWorkerWithDeps(
	cfg config.Config,
	store *db.Store,
	emb provider.EmbeddingProvider,
	vpResolved resolvedVoiceprint,
	vpThresholds voiceprint.MatchThresholds,
	resolvedONNX config.ResolvedONNX,
	localInferMonitor *provider.LocalInferMonitor,
	logger *slog.Logger,
) (*pipeline.Worker, error) {
	vadCfg := buildPipelineVADConfig(cfg, resolvedONNX)

	vpCfg := buildWorkerVoiceprintConfig(cfg, vpResolved, vpThresholds)

	var err error
	if emb == nil && cfg.EmbeddingEnabled() {
		emb, err = buildEmbeddingProvider(cfg)
		if err != nil {
			return nil, err
		}
	}

	var (
		llmClient provider.LLMClient
		llmCfg    provider.LLMClientConfig
		llm       provider.LLMProvider
	)
	if cfg.LLMEnabled() {
		llmCfg = buildLLMProviderConfig(cfg)
		llmClient, err = provider.NewLLMClient(llmCfg)
		if err != nil {
			return nil, err
		}
		llm = llmClient
	}

	var corrector provider.TranscriptCorrector
	if cfg.CorrectionActive() {
		corrCfg := buildCorrectionProviderConfig(cfg)
		if llmClient != nil && sameLLMProviderConfig(llmCfg, corrCfg) {
			corrector = llmClient
		} else {
			corrector, err = provider.NewLLMClient(corrCfg)
			if err != nil {
				return nil, fmt.Errorf("init transcript corrector: %w", err)
			}
		}
	}
	hasCognitive := emb != nil || llm != nil || corrector != nil

	effASR := cfg.EffectiveASRProvider()
	autoDiscoverLocalInfer := effASR == "" && localInferMonitor != nil

	if effASR == "" && !autoDiscoverLocalInfer || effASR == "disabled" {
		if !cfg.VADEnabled() && !vpCfg.Enabled && !hasCognitive {
			return nil, nil
		}
		return pipeline.NewWorker(pipeline.WorkerConfig{
			Store:                     store,
			DataDir:                   cfg.DataDir,
			SliceOnly:                 true,
			Embedding:                 emb,
			LLM:                       llm,
			Corrector:                 corrector,
			CorrectionMaxWindowTokens: cfg.CorrectionMaxWindowTokens,
			CorrectionAudioGrounded:   cfg.CorrectionAudioGrounded,
			CorrectionAudioMode:       cfg.EffectiveCorrectionAudioMode(),
			FFmpegBin:                 cfg.FFmpegBin,
			VAD:                       vadCfg,
			Voiceprint:                vpCfg,
			ShortEpisodeMaxDuration:   cfg.ShortEpisodeMaxDuration,
			Workers:                   cfg.PipelineWorkers,
			LeaseTTL:                  cfg.PipelineLeaseTTL,
			PollInterval:              cfg.PipelinePollInterval,
			Logger:                    logger,
		})
	}

	var (
		asrProviderName      string
		asr                  provider.ASRProvider
		asrReady             func() bool
		sliceReady           func() bool
		serializeDualTrack   bool
		dualTrackMaxWindow   time.Duration
		singleTrackMaxWindow time.Duration
		asrMaxRawBytes       int64
	)
	switch {
	case effASR == "local_infer" || autoDiscoverLocalInfer:
		asrProviderName = "local_infer"
		rootURL := cmp.Or(cfg.NormalizedLocalInferURL(), defaultLocalInferDiscoveryURL)
		if localInferMonitor != nil && localInferMonitor.Status().URL != "" {
			rootURL = localInferMonitor.Status().URL
		}
		asr, err = provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
			ProviderName:     "local_infer",
			BaseURL:          rootURL + "/v1",
			APIKey:           cfg.LocalInferAPIKey,
			AllowEmptyAPIKey: true,
			Model:            cmp.Or(cfg.ASRModel, config.DefaultLocalInferModel),
			Language:         cfg.ASRLanguage,
			ResponseFormat:   cfg.ASRResponseFormat,
			AlwaysDiarize:    true,
			Timeout:          cfg.EffectiveLocalInferASRTimeout(),
		})
		serializeDualTrack = true
		maxWin := cfg.EffectiveLocalInferMaxWindow()
		dualTrackMaxWindow = maxWin
		singleTrackMaxWindow = maxWin
		if localInferMonitor != nil {
			asrReady = localInferMonitor.IsOnline
		}
	case effASR == "openai_compat":
		asrProviderName = "openai_compat"
		asr, err = provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
			BaseURL:        cfg.ASRBaseURL,
			APIKey:         cfg.ASRAPIKey,
			Model:          cfg.ASRModel,
			Language:       cfg.ASRLanguage,
			ResponseFormat: cfg.ASRResponseFormat,
			Timeout:        cfg.ASRTimeout,
		})
	case effASR == "deepgram":
		asrProviderName = "deepgram"
		asr, err = provider.NewDeepgramASR(provider.DeepgramASRConfig{
			BaseURL:  cfg.ASRBaseURL,
			APIKey:   cfg.ASRAPIKey,
			Model:    cfg.ASRModel,
			Language: cfg.ASRLanguage,
		})
	case effASR == "seed_asr":
		asrProviderName = "seed_asr"
		asr, err = provider.NewSeedASR(provider.SeedASRConfig{
			BaseURL:    cfg.EffectiveSeedASRBaseURL(),
			APIKey:     cfg.EffectiveSeedASRAPIKey(),
			ResourceID: cfg.EffectiveSeedASRResourceID(),
			Timeout:    cfg.EffectiveSeedASRTimeout(),
			FFmpegBin:  cfg.FFmpegBin,
		})
		dualTrackMaxWindow = provider.SeedASRMaxWindowDuration
		singleTrackMaxWindow = provider.SeedASRMaxWindowDuration
		asrMaxRawBytes = provider.SeedASRMaxRawAudioBytes
	default:
		return nil, fmt.Errorf("unsupported ASR provider %q", effASR)
	}
	if err != nil {
		return nil, err
	}

	return pipeline.NewWorker(pipeline.WorkerConfig{
		Store:                     store,
		DataDir:                   cfg.DataDir,
		ASRProviderName:           asrProviderName,
		ASR:                       asr,
		ASRReady:                  asrReady,
		SliceReady:                sliceReady,
		SerializeDualTrack:        serializeDualTrack,
		DualTrackMaxWindow:        dualTrackMaxWindow,
		SingleTrackMaxWindow:      singleTrackMaxWindow,
		ASRMaxRawBytes:            asrMaxRawBytes,
		Embedding:                 emb,
		LLM:                       llm,
		Corrector:                 corrector,
		CorrectionMaxWindowTokens: cfg.CorrectionMaxWindowTokens,
		CorrectionAudioGrounded:   cfg.CorrectionAudioGrounded,
		CorrectionAudioMode:       cfg.EffectiveCorrectionAudioMode(),
		ASRLanguage:               cfg.ASRLanguage,
		FFmpegBin:                 cfg.FFmpegBin,
		VAD:                       vadCfg,
		Voiceprint:                vpCfg,
		ShortEpisodeMaxDuration:   cfg.ShortEpisodeMaxDuration,
		Workers:                   cfg.PipelineWorkers,
		LeaseTTL:                  cfg.PipelineLeaseTTL,
		PollInterval:              cfg.PipelinePollInterval,
		Logger:                    logger,
	})
}

func buildPullSyncScheduler(cfg config.Config, store *db.Store, ingestSvc *ingest.Service, logger *slog.Logger) (*pullsync.Scheduler, error) {
	loc, err := cfg.Location()
	if err != nil {
		return nil, err
	}
	mgr, err := buildPullSyncManager(cfg, store, ingestSvc, loc, logger)
	if err != nil {
		return nil, err
	}
	return mgr.Scheduler(), nil
}

func buildPullSyncManager(cfg config.Config, store *db.Store, ingestSvc *ingest.Service, loc *time.Location, logger *slog.Logger) (*pullsync.Manager, error) {
	if logger == nil {
		logger = slog.Default()
	}

	var (
		schedules    []pullsync.AdapterSchedule
		plaudAdapter pullsync.SourceAdapter
		ankerAdapter pullsync.SourceAdapter
	)
	if cfg.PlaudEnabled {
		adapter, err := pullsync.NewPlaudAdapter(pullsync.PlaudAdapterConfig{
			APIBaseURL:     cfg.PlaudAPIBaseURL,
			ReadAPIBaseURL: cfg.PlaudReadAPIBaseURL,
			RefreshURL:     cfg.PlaudRefreshURL,
			TokenFile:      cfg.PlaudTokenFile,
			ClientID:       cfg.PlaudClientID,
			MaxFileBytes:   min(cfg.MaxUploadBytes, pullsync.DefaultPlaudMaxFileBytes),
			Logger:         logger,
			IsSynced: func(checkCtx context.Context, externalID string) bool {
				existing, ok, err := store.GetPullSyncItem(checkCtx, pullsync.PlaudSourceName, externalID)
				if err != nil || !ok {
					return false
				}
				if existing.Status == db.PullSyncItemStatusDeleted || existing.Status == db.PullSyncItemStatusFailed {
					return true
				}
				intact, checkErr := ingestSvc.IsPullSyncItemArchiveIntact(checkCtx, existing)
				return checkErr == nil && intact
			},
		})
		if err != nil {
			return nil, fmt.Errorf("init plaud pullsync adapter: %w", err)
		}
		plaudAdapter = adapter
		schedules = append(schedules, pullsync.AdapterSchedule{
			Adapter:      plaudAdapter,
			PollInterval: cfg.PlaudPollInterval,
		})
	}
	if cfg.AnkerLarkEnabled {
		binStatus := pullsync.CheckAnkerLarkBinary(cfg.AnkerLarkBin)
		if !binStatus.Available {
			logger.Warn("anker_lark enabled but lark-cli binary is unavailable; sync will fail until lark-cli is installed or mounted",
				"bin", binStatus.ConfiguredBin,
				"err", binStatus.Error,
				"hint", "install lark-cli on the host or mount host lark-cli and its credential directory into the container (see apps/server/README.md)",
			)
		}
		adapter, err := pullsync.NewAnkerLarkAdapter(pullsync.AnkerLarkConfig{
			Bin:            cfg.AnkerLarkBin,
			Profile:        cfg.AnkerLarkProfile,
			OwnerIDs:       cfg.AnkerLarkOwnerIDs,
			FilterMode:     pullsync.AnkerLarkFilterMode(cfg.AnkerLarkFilterMode),
			CommandTimeout: cfg.AnkerLarkCommandTimeout,
			MaxFileBytes:   min(cfg.MaxUploadBytes, pullsync.MaxAnkerLarkFileBytes),
			Logger:         logger,
		})
		if err != nil {
			return nil, fmt.Errorf("init anker lark adapter: %w", err)
		}
		ankerAdapter = adapter
		schedules = append(schedules, pullsync.AdapterSchedule{
			Adapter:      ankerAdapter,
			PollInterval: cfg.AnkerLarkPollInterval,
		})
	}

	var (
		runner    *pullsync.Runner
		scheduler *pullsync.Scheduler
		err       error
	)
	if len(schedules) > 0 {
		runner, err = pullsync.NewRunner(pullsync.RunnerConfig{
			Store:          store,
			Ingest:         ingestSvc,
			Location:       loc,
			Logger:         logger,
			ItemTimeout:    15 * time.Minute,
			SecretProvider: func() []string { return pullsync.PlaudTokenSecrets(cfg.PlaudTokenFile) },
		})
		if err != nil {
			return nil, fmt.Errorf("init pullsync runner: %w", err)
		}
		scheduler, err = pullsync.NewScheduler(pullsync.SchedulerConfig{
			Runner:    runner,
			Schedules: schedules,
			Logger:    logger,
		})
		if err != nil {
			return nil, fmt.Errorf("init pullsync scheduler: %w", err)
		}
	}

	return pullsync.NewManager(pullsync.ManagerConfig{
		Store:     store,
		Runner:    runner,
		Scheduler: scheduler,
		Plaud: pullsync.SourceConfig{
			Adapter:      plaudAdapter,
			Enabled:      cfg.PlaudEnabled,
			PollInterval: cfg.PlaudPollInterval,
		},
		PlaudTokenFile: cfg.PlaudTokenFile,
		PlaudClientID:  cfg.PlaudClientID,
		AnkerLark: pullsync.SourceConfig{
			Adapter:      ankerAdapter,
			Enabled:      cfg.AnkerLarkEnabled,
			PollInterval: cfg.AnkerLarkPollInterval,
		},
		AnkerLarkBin: cfg.AnkerLarkBin,
	})
}
