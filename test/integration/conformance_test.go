//go:build integration

package integration

import (
	"testing"

	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire/store/conformance"
	"github.com/stretchr/testify/require"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
)

func TestStoreConformance(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	pool := f.runtime(t, 8)
	reset := func(t *testing.T) *postgres.Store {
		t.Helper()
		_, err := pool.Exec(t.Context(), "DELETE FROM desire_store.desires")
		require.NoError(t, err)
		return postgres.New(pool)
	}
	t.Run("spec", func(t *testing.T) {
		conformance.RunSpecStoreSuite(t, func(t *testing.T) desire.SpecStore { return reset(t) })
	})
	t.Run("status", func(t *testing.T) {
		conformance.RunStatusStoreSuite(t, func(t *testing.T) desire.StatusStore { return reset(t) })
	})
	t.Run("sweeper", func(t *testing.T) {
		conformance.RunSweeperStoreSuite(t, func(t *testing.T) conformance.SweeperFixture {
			s := reset(t)
			return conformance.SweeperFixture{Spec: s, Status: s, Sweeper: s.Sweeper()}
		})
	})
}
