package state

// The operational schema under versioned schema migrations (plan §6, §9):
// a mutating legacy command applies the pending migrations of
// magnetico_migration (and adopts an RC2 v2 schema) on its own run-lock
// connection while it holds MigrationRun; read-only commands only read the
// migration status.

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/buildinfo"
	statemig "github.com/skobkin/magnetico-web/internal/migration/state/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

// hasMigrationHistory reports whether magnetico_migration has its
// schema_migrations table (catalog read only).
func hasMigrationHistory(ctx context.Context, q Queryer) (bool, error) {
	var ok bool
	err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'magnetico_migration' AND c.relname = 'schema_migrations' AND c.relkind = 'r')`).Scan(&ok)
	return ok, err
}

// MigrateOperationalSchema brings magnetico_migration to this binary's
// version for a mutating legacy command that holds the run lock: the existing
// exact-v1 → v2 upgrade of a schema without history (EnsureOperationalSchema),
// then adoption of the RC2 v2 schema and the pending migrations, run by the
// schema migration runner on the run-lock connection (it takes SchemaMigrate
// there and never MigrationRun again). create initialises an absent schema
// (a fresh import); otherwise an absent schema is left absent. A history from
// a newer release is refused (no downgrade).
func MigrateOperationalSchema(ctx context.Context, pool *pgxpool.Pool, lock *RunLock, create bool, log schemamig.Logger) error {
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = 'magnetico_migration')`).Scan(&exists); err != nil {
		return err
	}
	if !exists && !create {
		return nil
	}
	if err := EnsureOperationalSchema(ctx, pool); err != nil {
		return err
	}
	return lock.With(ctx, func(conn *pgx.Conn) error {
		_, err := schemamig.Migrate(ctx, "", []*schemamig.Set{statemig.Set()}, schemamig.Options{
			AppVersion: buildinfo.Info().Version, Create: create, RunLock: conn, Log: log,
		})
		return err
	})
}

// OperationalSchemaStatus is the read-only migration status of
// magnetico_migration (no lock, SELECTs only).
func OperationalSchemaStatus(ctx context.Context, q Queryer) (*schemamig.Report, error) {
	return schemamig.Status(ctx, q, statemig.Set())
}
