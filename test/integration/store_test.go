//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func identity(typ desire.DesireType, name string) desire.Identity {
	return desire.Identity{
		ManagementCluster: partition, Type: typ, Group: "apps.example", Resource: "deployments",
		Namespace: "default", Name: name,
	}
}

func onTarget(id desire.Identity, typ desire.DesireType) desire.Identity { id.Type = typ; return id }

func TestStoreAtomicity(t *testing.T) {
	const forcedDeleteInsertSQLState = "P1671"
	f := postgresFixture(t)
	f.migrate(t)
	owner := f.owner(t)
	observer := f.connect(t, "postgres", adminPassword)
	s := postgres.New(f.runtime(t, 4))
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	_, err := owner.Exec(ctx, `
		CREATE FUNCTION desire_store.test_insert() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			IF NEW.name = convert_to('rollback','UTF8') AND NEW.type = 'delete' THEN
				RAISE EXCEPTION 'forced insert failure' USING ERRCODE = '`+forcedDeleteInsertSQLState+`';
			END IF;
			IF NEW.type = 'apply' AND NEW.name <> convert_to('rollback','UTF8') THEN
				PERFORM pg_advisory_xact_lock(718, 1);
			END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER test_insert BEFORE INSERT ON desire_store.desires
			FOR EACH ROW EXECUTE FUNCTION desire_store.test_insert();`)
	require.NoError(t, err)
	apply := func(name string) desire.ApplyDesire {
		return desire.ApplyDesire{
			Identity: identity(desire.TypeApply, name), Owner: adapter,
			Spec: desire.ApplySpec{KubeContent: json.RawMessage(`{}`)},
		}
	}
	t.Run("supersede rolls back both writes", func(t *testing.T) {
		want, err := s.CreateApplyDesire(ctx, apply("rollback"))
		require.NoError(t, err)
		id := onTarget(want.Identity, desire.TypeDelete)
		_, err = s.CreateDeleteDesire(ctx, desire.DeleteDesire{Identity: id, Owner: adapter})
		require.ErrorContains(t, err, "SQLSTATE "+forcedDeleteInsertSQLState)
		got, err := s.GetApplyDesire(ctx, want.Identity)
		require.NoError(t, err)
		require.Equal(t, want, got)
		_, err = s.GetDeleteDesire(ctx, id)
		require.ErrorIs(t, err, desire.ErrNotFound)
	})
	for _, tc := range []struct {
		name      string
		contender func(context.Context, desire.ApplyDesire) error
		want      error
	}{
		{"cross-type-owner", func(ctx context.Context, a desire.ApplyDesire) error {
			_, err := s.CreateReadDesire(ctx, desire.ReadDesire{
				Identity: onTarget(a.Identity, desire.TypeRead), Owner: otherAdapter, TargetVersion: "v1",
			})
			return err
		}, desire.ErrOwnerConflict},
		{"duplicate", func(ctx context.Context, a desire.ApplyDesire) error {
			_, err := s.CreateApplyDesire(ctx, a)
			return err
		}, desire.ErrAlreadyExists},
		{"prefix-overlap", func(ctx context.Context, a desire.ApplyDesire) error {
			sel := desire.PrefixSelector{Group: "apps", Name: a.Identity.Name}
			return s.DeleteByPrefix(ctx, a.Identity.ManagementCluster, sel)
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lock, err := owner.Begin(ctx)
			require.NoError(t, err)
			defer func() { _ = lock.Rollback(ctx) }()
			_, err = lock.Exec(ctx, `SELECT pg_advisory_xact_lock(718, 1)`)
			require.NoError(t, err)
			item := apply(tc.name)
			first := make(chan error, 1)
			go func() { _, createErr := s.CreateApplyDesire(ctx, item); first <- createErr }()
			waitForBlocked(t, observer, 1, `INSERT INTO desire_store.desires%`)
			second := make(chan error, 1)
			go func() { second <- tc.contender(ctx, item) }()
			waitForBlocked(t, observer, 1, `SELECT pg_catalog.pg_advisory_xact_lock($1)`)
			require.NoError(t, lock.Rollback(ctx))
			require.NoError(t, <-first)
			require.ErrorIs(t, <-second, tc.want)
			_, err = s.GetApplyDesire(ctx, item.Identity)
			if tc.want == nil {
				require.ErrorIs(t, err, desire.ErrNotFound)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestStoreStorageEncoding(t *testing.T) {
	f := postgresFixture(t)
	f.migrate(t)
	s := postgres.New(f.runtime(t, 2))
	ctx := t.Context()
	const raw = "system:controller\x00\xff"
	id := identity(desire.TypeApply, raw)
	initial := json.RawMessage(`{ "n": 9007199254740993, "k": "\u0000" }`)
	a, err := s.CreateApplyDesire(ctx, desire.ApplyDesire{
		Identity: id, Owner: raw, OriginID: raw, Spec: desire.ApplySpec{KubeContent: initial},
	})
	require.NoError(t, err)
	loaded, err := s.GetApplyDesire(ctx, id)
	require.NoError(t, err)
	require.Equal(t, a, loaded)
	require.Equal(t, initial, loaded.Spec.KubeContent)
	equivalent := json.RawMessage(`{"k":"\u0000","n":9007199254740993}`)
	a, err = s.UpdateApplyDesireSpec(ctx, id, desire.ApplySpec{KubeContent: equivalent}, raw, 1)
	require.NoError(t, err)
	require.Equal(t, int64(1), a.Generation)
	changed := json.RawMessage(`{"k":"\u0000","n":9007199254740993.0}`)
	a, err = s.UpdateApplyDesireSpec(ctx, id, desire.ApplySpec{KubeContent: changed}, raw, 2)
	require.NoError(t, err)
	require.Equal(t, int64(2), a.Generation)
	require.ErrorIs(t, s.DeleteApplyDesire(ctx, id, otherAdapter, 1), desire.ErrVersionConflict)

	readID := onTarget(id, desire.TypeRead)
	_, err = s.CreateReadDesire(ctx, desire.ReadDesire{Identity: readID, Owner: raw, OriginID: raw, TargetVersion: raw})
	require.NoError(t, err)
	status := desire.ReadStatus{KubeContent: initial, Status: desire.Status{Conditions: []metav1.Condition{{
		Type: "Successful", Status: metav1.ConditionTrue, Reason: raw, Message: "ordinary text", ObservedGeneration: 1,
		LastTransitionTime: metav1.NewTime(time.Unix(12, 345).UTC()),
	}}}}
	_, err = s.UpdateReadDesireStatus(ctx, readID, status)
	require.NoError(t, err)
	r, err := s.GetReadDesire(ctx, readID)
	require.NoError(t, err)
	require.Equal(t, int64(1), r.Version)
	require.Equal(t, raw, r.TargetVersion)
	require.Equal(t, status, r.Status)
	reads, err := s.ListReadDesires(ctx, partition)
	require.NoError(t, err)
	require.Equal(t, []desire.ReadDesire{r}, reads)

	neighbor := identity(desire.TypeApply, "other")
	neighbor.ManagementCluster = "mc-other"
	_, err = s.CreateApplyDesire(ctx, desire.ApplyDesire{
		Identity: neighbor, Owner: raw, Spec: desire.ApplySpec{KubeContent: initial},
	})
	require.NoError(t, err)
	for _, sel := range []desire.PrefixSelector{{Group: "apps%"}, {Resource: "deploy_"},
		{Group: "apps\x00"}, {Group: "apps\xff"}, {Resource: "deploy\x00"}, {Resource: "deploy\xff"},
		{Name: "system:controller"},
	} {
		require.NoError(t, s.DeleteByPrefix(ctx, partition, sel))
		stored, readErr := s.GetApplyDesire(ctx, id)
		require.NoError(t, readErr, "selector %+v", sel)
		require.Equal(t, changed, stored.Spec.KubeContent)
	}
	sel := desire.PrefixSelector{Group: "apps", Resource: "deploy", Name: raw}
	require.NoError(t, s.DeleteByPrefix(ctx, partition, sel))
	_, err = s.GetApplyDesire(ctx, id)
	require.ErrorIs(t, err, desire.ErrNotFound)
	_, err = s.GetReadDesire(ctx, readID)
	require.ErrorIs(t, err, desire.ErrNotFound)
	_, err = s.GetApplyDesire(ctx, neighbor)
	require.NoError(t, err)
}
