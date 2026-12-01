package database

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
)

const (
	migrationTimeout  = 30 * time.Second
	migrationLockWait = 5 * time.Second
	// The two-integer PostgreSQL lock key space is disjoint from bigint locks.
	migrationLockNamespace = int32(0x48464453) // HFDS
	migrationLockID        = int32(1)
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrate runs forward migrations on one dedicated connection. Closing the
// session releases the lock on every path, even after the caller cancels.
func Migrate(ctx context.Context, opts config.Database) (err error) {
	conn, err := Dial(ctx, opts)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, Close(conn)) }()
	return migrate(ctx, conn, migrations)
}

func migrate(ctx context.Context, conn *pgx.Conn, source fs.FS) error {
	ctx, cancel := context.WithTimeout(ctx, migrationTimeout)
	defer cancel()
	var ownsSchema bool
	if err := conn.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_namespace
			WHERE nspname = 'desire_store' AND nspowner = current_user::regrole
		)`).Scan(&ownsSchema); err != nil {
		return migrationError("check schema ownership", err)
	}
	if !ownsSchema {
		return errors.New("migrate requires the login that owns the provisioned desire_store schema")
	}
	lockCtx, stop := context.WithTimeout(ctx, migrationLockWait)
	_, lockErr := conn.Exec(lockCtx, `SELECT pg_catalog.pg_advisory_lock($1, $2)`, migrationLockNamespace, migrationLockID)
	stop()
	if lockErr != nil {
		return migrationError("acquire migration lock", lockErr)
	}
	if err := initializeLedger(ctx, conn); err != nil {
		return migrationError("initialize migration ledger", err)
	}
	return applyPendingMigrations(ctx, conn, source)
}

// applyPendingMigrations runs on the session that holds the migration lock.
func applyPendingMigrations(ctx context.Context, conn *pgx.Conn, source fs.FS) error {
	files, err := fs.Glob(source, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("list embedded migrations: %w", err)
	}
	var previous int64
	for _, path := range files { // fs.Glob returns lexical order; filenames are zero-padded.
		versionText, _, _ := strings.Cut(strings.TrimPrefix(path, "migrations/"), "_")
		version, err := strconv.ParseInt(versionText, 10, 64)
		if err != nil || version <= previous {
			return fmt.Errorf("invalid or out-of-order migration version: %s", path)
		}
		previous = version
		var applied bool
		const checkVersion = `SELECT EXISTS (SELECT 1 FROM desire_store.schema_migrations WHERE version = $1)`
		if queryErr := conn.QueryRow(ctx, checkVersion, version).Scan(&applied); queryErr != nil {
			return migrationError("read migration ledger", queryErr)
		}
		if applied {
			continue
		}
		sql, err := fs.ReadFile(source, path)
		if err != nil {
			return fmt.Errorf("read embedded migration %s: %w", path, err)
		}
		if err := migrationTx(ctx, conn, func(tx pgx.Tx) error {
			// Only embedded SQL uses the simple protocol to run multiple DDL
			// statements. The version is bound separately in the same transaction.
			if _, err := tx.Exec(ctx, string(sql), pgx.QueryExecModeSimpleProtocol); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO desire_store.schema_migrations (version) VALUES ($1)`, version)
			return err
		}); err != nil {
			return migrationError("apply migration "+path, err)
		}
	}
	return nil
}

func initializeLedger(ctx context.Context, conn *pgx.Conn) error {
	var exists bool
	const checkLedger = `SELECT pg_catalog.to_regclass('desire_store.schema_migrations') IS NOT NULL`
	if err := conn.QueryRow(ctx, checkLedger).Scan(&exists); err != nil || exists {
		return err
	}
	return migrationTx(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `CREATE TABLE desire_store.schema_migrations (
			version bigint PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `REVOKE ALL ON TABLE desire_store.schema_migrations FROM PUBLIC, desire_store_app`)
		return err
	})
}

func migrationTx(ctx context.Context, conn *pgx.Conn, run func(pgx.Tx) error) (err error) {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()
		if rollbackErr := tx.Rollback(cleanup); rollbackErr != nil && !errors.Is(rollbackErr, pgx.ErrTxClosed) {
			err = errors.Join(err, rollbackErr)
		}
	}()
	if err := run(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func migrationError(action string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return fmt.Errorf("%s: PostgreSQL deadline exceeded", action)
	}
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s: canceled", action)
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return fmt.Errorf("%s: PostgreSQL error (SQLSTATE %s)", action, pgErr.SQLState())
	}
	return fmt.Errorf("%s: PostgreSQL operation failed", action)
}
