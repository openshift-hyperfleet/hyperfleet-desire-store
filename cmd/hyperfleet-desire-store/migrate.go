package main

import (
	"fmt"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/database"
)

func newMigrateCommand() *cobra.Command {
	cfg := config.DefaultDatabase()
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Apply Desire Store PostgreSQL migrations as the schema owner",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := config.ApplyEnv(cmd.Flags()); err != nil {
				return fmt.Errorf("invalid configuration: %w", err)
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGTERM, syscall.SIGINT)
			defer stop()
			if err := database.Migrate(ctx, cfg); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "Desire Store migrations complete")
			return err
		},
	}
	cfg.BindFlags(cmd.Flags())
	return cmd
}
