package database

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/auth"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
)

var errCallerCapacity = errors.New("caller database concurrency limit reached")

type callerKey struct {
	class               auth.CallerClass
	identity, partition string
}

// Admission reserves database capacity for an authorized REST operation.
type Admission struct {
	pool                             *pgxpool.Pool
	acquireTimeout, operationTimeout time.Duration
	perCaller                        int
	mu                               sync.Mutex
	active                           map[callerKey]int
}

func NewAdmission(pool *pgxpool.Pool, acquireTimeout, operationTimeout time.Duration) *Admission {
	return &Admission{pool: pool, perCaller: int(pool.Config().MaxConns) - 1,
		acquireTimeout: acquireTimeout, operationTimeout: operationTimeout, active: make(map[callerKey]int)}
}

// Acquire covers admission and checkout with one budget. All subsequent store
// calls share the returned context, deadline, and checked-out connection.
func (a *Admission) Acquire(ctx context.Context, caller auth.Caller) (context.Context, func(), error) {
	acquire, stop := context.WithTimeout(ctx, a.acquireTimeout)
	defer stop()
	key := callerKey{class: caller.Class, identity: caller.Identity}
	if caller.Class == auth.ClassRemoteApplier {
		key.partition = caller.Partition
	}
	if !a.reserve(key) {
		return nil, nil, errCallerCapacity
	}
	conn, err := a.pool.Acquire(acquire)
	if err != nil {
		a.release(key)
		if acquire.Err() != nil {
			return nil, nil, acquire.Err()
		}
		return nil, nil, errors.New("PostgreSQL connection checkout failed")
	}
	op, cancel := context.WithTimeout(ctx, a.operationTimeout)
	return postgres.WithConnection(op, conn), func() {
		cancel()
		conn.Release()
		a.release(key)
	}, nil
}

func (a *Admission) reserve(key callerKey) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[key] >= a.perCaller {
		return false
	}
	a.active[key]++
	return true
}

func (a *Admission) release(key callerKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.active[key] == 1 {
		delete(a.active, key)
	} else {
		a.active[key]--
	}
}
