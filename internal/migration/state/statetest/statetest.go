// Package statetest is test support for packages that need the operational
// schema magnetico_migration without a migration run: it creates the schema
// the way a fresh `migrate torrents` does, through the schema migration
// runner under the run lock. Imported by tests only.
package statetest

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/migration/state"
)

// InitOperationalSchema creates magnetico_migration in the database of pool
// at this binary's version.
func InitOperationalSchema(t testing.TB, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	lock, err := state.AcquireRunLock(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatalf("run lock: %v", err)
	}
	defer lock.Release(ctx)
	if err := state.MigrateOperationalSchema(ctx, pool, lock, true, nil); err != nil {
		t.Fatalf("operational schema: %v", err)
	}
}
