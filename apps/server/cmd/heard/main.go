package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/tiaot33/heard/apps/server/internal/config"
	"github.com/tiaot33/heard/apps/server/internal/db"
	"github.com/tiaot33/heard/apps/server/internal/httpapi"
	"github.com/tiaot33/heard/apps/server/internal/ingest"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "heard: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: heard serve [flags]")
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:])
	default:
		return fmt.Errorf("unknown subcommand %q (expected: serve)", args[0])
	}
}

func runServe(args []string) error {
	cfg, err := config.Load(args, os.Getenv)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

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

	svc, err := ingest.NewService(store, cfg.ArchiveDir(), logger)
	if err != nil {
		return fmt.Errorf("init ingest service: %w", err)
	}

	watcher, err := ingest.NewWatcher(cfg.InboxDir, cfg.InboxPollInterval, svc, logger)
	if err != nil {
		return fmt.Errorf("init inbox watcher: %w", err)
	}

	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}

	handler := httpapi.NewHandler(svc, cfg.AuthToken, cfg.MaxUploadBytes, logger)
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		// Leave WriteTimeout unset so slow streaming uploads (>60s) are not cut off
		// before the handler starts writing the response; writeJSON sets a per-response deadline.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		watcher.Run(ctx)
	})

	errCh := make(chan error, 1)
	go func() {
		logger.Info("heard server listening",
			"addr", listener.Addr().String(),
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
