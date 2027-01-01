// Command svazer-router runs the Svazer Router: an OpenAI-compatible LLM
// router with combo chains, automatic fallback, cooldowns and key rotation.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/svazerID/svazer-router/internal/config"
	"github.com/svazerID/svazer-router/internal/router"
)

// version is set at build time via -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	configPath := flag.String("config", "config.yaml", "path to the YAML config file")
	checkOnly := flag.Bool("check", false, "validate the config and exit")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("svazer-router", version)
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	slog.SetDefault(logger)

	if err := config.LoadDotEnv(*configPath); err != nil {
		logger.Error("could not load .env file", "error", err.Error())
		os.Exit(1)
	}
	var cfg *config.Config
	var err error
	if *checkOnly {
		// Validate without generating keys or printing a secret.
		cfg, err = config.LoadForCheck(*configPath)
	} else {
		cfg, err = config.Load(*configPath)
	}
	if err != nil {
		logger.Error("invalid config", "error", err.Error())
		os.Exit(1)
	}
	if *checkOnly {
		fmt.Printf("config OK: %d provider(s), %d combo(s), listen %s\n",
			len(cfg.Providers), len(cfg.Combos), cfg.Server.Addr)
		return
	}
	router.LogGeneratedKeys(logger, cfg)
	if len(cfg.Auth.RouterKeys) == 0 && cfg.Auth.AllowNoAuth {
		logger.Warn("auth.allow_no_auth is true: the API is open to anyone who can reach it")
	}

	r := router.New(cfg, *configPath, version, logger)
	server := &http.Server{
		Addr:              cfg.Server.Addr,
		Handler:           r.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// No WriteTimeout: streaming responses may run for minutes.
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go r.WatchConfig(ctx)

	// SIGHUP triggers an immediate config reload.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			if err := r.Reload(); err != nil {
				logger.Error("config reload failed; keeping previous config", "error", err.Error())
			}
		}
	}()

	r.StartProbes(ctx)

	errCh := make(chan error, 1)
	go func() {
		logger.Info("svazer-router listening",
			"addr", cfg.Server.Addr, "version", version,
			"providers", len(cfg.Providers), "combos", len(cfg.Combos))
		errCh <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err.Error())
			os.Exit(1)
		}
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			logger.Error("server failed", "error", err.Error())
			os.Exit(1)
		}
	}
}
