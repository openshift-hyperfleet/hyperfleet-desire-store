package server

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/database"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/handlers"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/metrics"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/services"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
)

// NewAPI wires the production REST router. Close the validator after HTTP drains.
func NewAPI(ctx context.Context, cfg config.Config, pool *pgxpool.Pool,
	m *metrics.Metrics, logger *slog.Logger,
) (http.Handler, func(), error) {
	validator, err := auth.NewValidator(ctx, cfg.Wristband())
	if err != nil {
		return nil, nil, err
	}
	store := postgres.New(pool)
	gate := database.NewAdmission(pool, cfg.DBAcquireTimeout, cfg.DBOperationTimeout)
	service := services.NewDesireService(store, services.Options{
		SweeperIdentity: cfg.SweeperIdentity, Sweeper: store.Sweeper(), Acquire: gate.Acquire,
		References: store,
	})
	api, err := handlers.NewRouter(service, validator, m, logger)
	if err != nil {
		validator.Close()
		return nil, nil, err
	}
	return api, validator.Close, nil
}
