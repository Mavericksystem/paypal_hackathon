package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Mavericksystem/warden/core/internal/api"
	"github.com/Mavericksystem/warden/core/internal/config"
	"github.com/Mavericksystem/warden/core/internal/db"
	"github.com/Mavericksystem/warden/core/internal/intents"
	"github.com/Mavericksystem/warden/core/internal/nim"
	"github.com/Mavericksystem/warden/core/internal/policystore"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("warden stopped with an error", "error", err)
		os.Exit(1)
	}
}
func run(log *slog.Logger) error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := db.Connect(ctx, cfg.DatabaseURL, nil)
	if err != nil {
		return err
	}
	defer pool.Close()
	// Migrate takes an advisory lock, so several instances starting together are safe.
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}

	store := policystore.New(pool)

	// A nil interface (not a nil *nim.Client) makes intents fail closed to human approval.
	var checker intents.Checker
	nimCfg, err := nim.ConfigFromEnv(os.Getenv)
	switch {
	case err == nil:
		checker = nim.New(nimCfg)
		log.Info("AI checker enabled", "model", nimCfg.Model, "prompt_version", nim.PromptVersion)
	case errors.Is(err, nim.ErrNoAPIKey):
		log.Warn("no AI checker is configured: every intent that passes the policy rules goes to human approval")
	default:
		return err // a bad NIM_* setting must not silently turn the AI check off
	}
	svc := intents.New(pool, store, checker)
	if !cfg.Loopback() {
		log.Warn("listening on a non loopback address and there is no authentication yet", "addr", cfg.ListenAddr)
	}

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.New(svc, log),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}
