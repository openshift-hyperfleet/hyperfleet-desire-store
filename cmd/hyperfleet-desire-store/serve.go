package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/database"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/metrics"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/server"
)

// componentName is attached to every log record by the shared logger.
const componentName = "hyperfleet-desire-store"

func newServeCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the Desire Store API server",
	}

	cfg := config.Default()
	cfg.BindFlags(cmd.Flags())
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		// A malformed environment fails the command instead of being ignored.
		if err := config.ApplyEnv(cmd.Flags()); err != nil {
			cmd.SilenceUsage = true
			return fmt.Errorf("invalid configuration: %w", err)
		}
		return serve(cmd.Context(), cfg)
	}

	return cmd
}

// serve wires the configuration, logger, and servers together and blocks until
// a shutdown signal arrives.
func serve(ctx context.Context, cfg config.Config) error {
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	logger, err := cfg.Logger(componentName, version)
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	slog.SetDefault(logger)

	// SIGTERM is what Kubernetes sends on rollout; SIGINT keeps Ctrl-C working
	// locally. Both start the same graceful shutdown.
	shutdownCtx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	m := metrics.New(version, commit)
	opts := server.Options{
		Addr: cfg.ServerAddr, HealthAddr: cfg.HealthAddr, MetricsAddr: cfg.MetricsAddr,
		ShutdownTimeout: cfg.ShutdownTimeout,
	}
	return server.New(nil, m.Handler(), opts, logger).RunWithStartup(shutdownCtx,
		func(startupCtx context.Context) (http.Handler, func(), error) {
			pool, openErr := database.OpenPool(startupCtx, cfg.DB, cfg.DBMaxConcurrency)
			if openErr != nil {
				return nil, nil, fmt.Errorf("opening the runtime database pool: %w", openErr)
			}
			api, closeValidator, apiErr := server.NewAPI(startupCtx, cfg, pool, m, logger)
			if apiErr != nil {
				return nil, pool.Close, fmt.Errorf("constructing the REST API: %w", apiErr)
			}
			return api, func() {
				closeValidator()
				pool.Close()
			}, nil
		})
}
