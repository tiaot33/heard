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

var version = mcp.ServerVersion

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

	cfg, err := config.LoadLookup(serveArgs, lookupEnv)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeUsage(stdout)
			return nil
		}
		return err
	}
	return runServe(cfg)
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

func runServe(cfg config.Config) error {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	logStartupConfig(logger, cfg)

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

	ingestSvc, err := ingest.NewService(
		store,
		cfg.ArchiveDir(),
		logger,
		ingest.WithContinuousAudio(ingest.ContinuousAudioConfig{
			Enabled:           cfg.VADEnabled(),
			MinDuration:       cfg.VADMinDuration,
			MinSpeechDuration: cfg.VADMinSpeechDuration,
		}),
	)
	if err != nil {
		return fmt.Errorf("init ingest service: %w", err)
	}
	ingestSvc.SweepStaleTempFiles()

	watcher, err := ingest.NewWatcher(cfg.InboxDir, cfg.InboxPollInterval, ingestSvc, logger)
	if err != nil {
		return fmt.Errorf("init inbox watcher: %w", err)
	}

	emb, err := buildEmbeddingProvider(cfg)
	if err != nil {
		return fmt.Errorf("init embedding provider: %w", err)
	}

	vpExtractor, err := buildVoiceprintExtractor(cfg)
	if err != nil {
		return fmt.Errorf("init voiceprint extractor: %w", err)
	}
	vpThresholds := voiceprint.MatchThresholds{
		HighThreshold: cfg.VoiceprintHighThreshold,
		LowThreshold:  cfg.VoiceprintLowThreshold,
		MinMargin:     cfg.VoiceprintMargin,
		AutoBindSelf:  cfg.VoiceprintAutoBindSelf,
		TopK:          voiceprint.DefaultTopK,
	}

	appSvc, err := service.New(store, emb, service.WithVoiceprint(service.VoiceprintConfig{
		Enabled:              cfg.VoiceprintEnabled,
		Mode:                 cfg.VoiceprintMode,
		ModelID:              cfg.VoiceprintModelID,
		Extractor:            vpExtractor,
		Thresholds:           vpThresholds,
		MaxSamplesPerSpeaker: cfg.VoiceprintMaxSamplesPerSpeaker,
	}))
	if err != nil {
		return fmt.Errorf("init app service: %w", err)
	}

	pipelineWorker, err := buildPipelineWorkerWithVoiceprint(cfg, store, emb, vpExtractor, vpThresholds, logger)
	if err != nil {
		return fmt.Errorf("init pipeline worker: %w", err)
	}

	pullMgr, err := buildPullSyncManager(cfg, store, ingestSvc, logger)
	if err != nil {
		return fmt.Errorf("init pullsync manager: %w", err)
	}
	pullScheduler := pullMgr.Scheduler()

	webHandler, err := web.New(web.Config{
		Service:    appSvc,
		ArchiveDir: cfg.ArchiveDir(),
		AuthToken:  cfg.AuthToken,
		Logger:     logger,
	})
	if err != nil {
		return fmt.Errorf("init web UI handler: %w", err)
	}

	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}

	handler := httpapi.NewHandler(
		ingestSvc,
		cfg.AuthToken,
		cfg.MaxUploadBytes,
		logger,
		httpapi.WithService(appSvc),
		httpapi.WithPullSync(pullMgr),
		httpapi.WithWebHandler(webHandler),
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
		watcher.Run(ctx)
	})
	if pipelineWorker != nil {
		logger.Info("pipeline worker enabled",
			"asr_provider", cfg.ASRProvider,
			"slice_only", !cfg.PipelineEnabled(),
			"vad_mode", cfg.VADMode,
			"workers", cfg.PipelineWorkers,
			"embedding_enabled", cfg.EmbeddingEnabled(),
			"llm_enabled", cfg.LLMEnabled(),
			"correction_enabled", cfg.CorrectionEnabled,
			"voiceprint_enabled", cfg.VoiceprintEnabled,
			"voiceprint_mode", cfg.VoiceprintMode,
			"voiceprint_model_id", cfg.VoiceprintModelID,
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

	errCh := make(chan error, 1)
	go func() {
		logger.Info("heard server listening",
			"addr", listener.Addr().String(),
			"listen_addr", cfg.ListenAddr,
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
	return provider.NewOpenAICompatEmbedding(provider.OpenAICompatEmbeddingConfig{
		BaseURL: cfg.EmbeddingBaseURL,
		APIKey:  cfg.EmbeddingAPIKey,
		Model:   cfg.EmbeddingModel,
	})
}

func buildVoiceprintExtractor(cfg config.Config) (voiceprint.Extractor, error) {
	if !cfg.VoiceprintEnabled {
		return nil, nil
	}
	switch cfg.VoiceprintMode {
	case "cli":
		return voiceprint.NewCLIExtractor(voiceprint.CLIExtractorConfig{
			Bin:          cfg.VoiceprintBin,
			ModelID:      cfg.VoiceprintModelID,
			ModelPath:    cfg.VoiceprintModelPath,
			VADModelPath: cfg.VoiceprintVADModelPath,
			Timeout:      cfg.VoiceprintTimeout,
		})
	case "http":
		return voiceprint.NewHTTPExtractor(voiceprint.HTTPExtractorConfig{
			Endpoint: cfg.VoiceprintEndpoint,
			ModelID:  cfg.VoiceprintModelID,
			Timeout:  cfg.VoiceprintTimeout,
		})
	default:
		return nil, fmt.Errorf("unsupported voiceprint mode %q", cfg.VoiceprintMode)
	}
}

func buildPipelineWorker(cfg config.Config, store *db.Store, emb provider.EmbeddingProvider, logger *slog.Logger) (*pipeline.Worker, error) {
	vpExtractor, err := buildVoiceprintExtractor(cfg)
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
	return buildPipelineWorkerWithVoiceprint(cfg, store, emb, vpExtractor, vpThresholds, logger)
}

func buildPipelineWorkerWithVoiceprint(cfg config.Config, store *db.Store, emb provider.EmbeddingProvider, vpExtractor voiceprint.Extractor, vpThresholds voiceprint.MatchThresholds, logger *slog.Logger) (*pipeline.Worker, error) {
	vadCfg := pipeline.VADConfig{
		Mode:               cfg.VADMode,
		SileroBin:          cfg.VADSileroBin,
		SileroModel:        cfg.VADSileroModel,
		SileroThreshold:    cfg.VADSileroThreshold,
		MinGap:             cfg.VADMinGap,
		MaxEpisodeDuration: cfg.VADMaxEpisodeDuration,
		TrimSilenceGap:     cfg.VADTrimSilenceGap,
		MinSpeechDuration:  cfg.VADMinSpeechDuration,
		Padding:            cfg.VADPadding,
		FFmpegNoiseDB:      cfg.VADFFmpegNoiseDB,
	}

	vpCfg := pipeline.VoiceprintConfig{
		Enabled:              cfg.VoiceprintEnabled,
		ModelID:              cfg.VoiceprintModelID,
		Extractor:            vpExtractor,
		Thresholds:           vpThresholds,
		MaxSamplesPerSpeaker: cfg.VoiceprintMaxSamplesPerSpeaker,
		Timeout:              cfg.VoiceprintTimeout,
	}

	if !cfg.PipelineEnabled() {
		if !cfg.VADEnabled() && !cfg.VoiceprintEnabled {
			return nil, nil
		}
		return pipeline.NewWorker(pipeline.WorkerConfig{
			Store:                   store,
			DataDir:                 cfg.DataDir,
			SliceOnly:               true,
			FFmpegBin:               cfg.FFmpegBin,
			VAD:                     vadCfg,
			Voiceprint:              vpCfg,
			ShortEpisodeMaxDuration: cfg.ShortEpisodeMaxDuration,
			Workers:                 cfg.PipelineWorkers,
			LeaseTTL:                cfg.PipelineLeaseTTL,
			PollInterval:            cfg.PipelinePollInterval,
			Logger:                  logger,
		})
	}

	var (
		asr provider.ASRProvider
		err error
	)
	switch cfg.ASRProvider {
	case "openai_compat":
		asr, err = provider.NewOpenAICompatASR(provider.OpenAICompatASRConfig{
			BaseURL:  cfg.ASRBaseURL,
			APIKey:   cfg.ASRAPIKey,
			Model:    cfg.ASRModel,
			Language: cfg.ASRLanguage,
		})
	case "deepgram":
		asr, err = provider.NewDeepgramASR(provider.DeepgramASRConfig{
			BaseURL:  cfg.ASRBaseURL,
			APIKey:   cfg.ASRAPIKey,
			Model:    cfg.ASRModel,
			Language: cfg.ASRLanguage,
		})
	default:
		return nil, fmt.Errorf("unsupported ASR provider %q", cfg.ASRProvider)
	}
	if err != nil {
		return nil, err
	}

	if emb == nil && cfg.EmbeddingEnabled() {
		emb, err = buildEmbeddingProvider(cfg)
		if err != nil {
			return nil, err
		}
	}

	var (
		llmClient *provider.OpenAICompatLLM
		llm       provider.LLMProvider
	)
	if cfg.LLMEnabled() {
		llmClient, err = provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
			BaseURL: cfg.LLMBaseURL,
			APIKey:  cfg.LLMAPIKey,
			Model:   cfg.LLMModel,
		})
		if err != nil {
			return nil, err
		}
		llm = llmClient
	}

	var corrector provider.TranscriptCorrector
	if cfg.CorrectionEnabled {
		corrBaseURL := cfg.EffectiveCorrectionBaseURL()
		corrAPIKey := cfg.EffectiveCorrectionAPIKey()
		corrModel := cfg.EffectiveCorrectionModel()
		if llmClient != nil &&
			corrBaseURL == strings.TrimSpace(cfg.LLMBaseURL) &&
			corrAPIKey == strings.TrimSpace(cfg.LLMAPIKey) &&
			corrModel == strings.TrimSpace(cfg.LLMModel) {
			corrector = llmClient
		} else {
			corrector, err = provider.NewOpenAICompatLLM(provider.OpenAICompatLLMConfig{
				BaseURL: corrBaseURL,
				APIKey:  corrAPIKey,
				Model:   corrModel,
			})
			if err != nil {
				return nil, fmt.Errorf("init transcript corrector: %w", err)
			}
		}
	}

	return pipeline.NewWorker(pipeline.WorkerConfig{
		Store:                     store,
		DataDir:                   cfg.DataDir,
		ASR:                       asr,
		Embedding:                 emb,
		LLM:                       llm,
		Corrector:                 corrector,
		CorrectionMaxWindowTokens: cfg.CorrectionMaxWindowTokens,
		ASRLanguage:               cfg.ASRLanguage,
		FFmpegBin:                 cfg.FFmpegBin,
		VAD:                       vadCfg,
		Voiceprint: pipeline.VoiceprintConfig{
			Enabled:              cfg.VoiceprintEnabled,
			ModelID:              cfg.VoiceprintModelID,
			Extractor:            vpExtractor,
			Thresholds:           vpThresholds,
			MaxSamplesPerSpeaker: cfg.VoiceprintMaxSamplesPerSpeaker,
			Timeout:              cfg.VoiceprintTimeout,
		},
		ShortEpisodeMaxDuration: cfg.ShortEpisodeMaxDuration,
		Workers:                 cfg.PipelineWorkers,
		LeaseTTL:                cfg.PipelineLeaseTTL,
		PollInterval:            cfg.PipelinePollInterval,
		Logger:                  logger,
	})
}

func buildPullSyncScheduler(cfg config.Config, store *db.Store, ingestSvc *ingest.Service, logger *slog.Logger) (*pullsync.Scheduler, error) {
	mgr, err := buildPullSyncManager(cfg, store, ingestSvc, logger)
	if err != nil {
		return nil, err
	}
	return mgr.Scheduler(), nil
}

func buildPullSyncManager(cfg config.Config, store *db.Store, ingestSvc *ingest.Service, logger *slog.Logger) (*pullsync.Manager, error) {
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
			MaxFileBytes:   cfg.PlaudMaxFileBytes,
			Logger:         logger,
			IsSynced: func(checkCtx context.Context, externalID string) bool {
				existing, ok, err := store.GetPullSyncItem(checkCtx, pullsync.PlaudSourceName, externalID)
				if err != nil || !ok {
					return false
				}
				if existing.Status == db.PullSyncItemStatusDeleted {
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
			MaxFileBytes:   cfg.AnkerLarkMaxFileBytes,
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
