package state

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/pgtest"
)

func initInputForTest(t *testing.T) InitInput {
	t.Helper()
	runID, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	fp, _ := json.Marshal(map[string]any{"torrents": 1})
	return InitInput{RunID: runID, FingerprintRaw: fp, SourceAdapter: "sqlite-v1", ContractVersion: 1,
		CodecProfile: "v1", ExpectedTotal: 1, SourceMinID: 1, SourceMaxID: 1,
		Options: Options{Workers: 1, BatchSize: 10, MaxInflightBytes: 1 << 20}}
}

// The schema migration runner is the only creator of magnetico_migration:
// InitRun writes the first progress row and executes no schema DDL, so an
// object a later migration removed is never recreated, and an absent or not
// up-to-date schema is refused.
func TestInitRunExecutesNoSchemaDDL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	relations := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'magnetico_migration'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if _, err := InitRun(ctx, pool, initInputForTest(t)); !errors.Is(err, ErrRunStateCorrupt) {
		t.Fatalf("absent schema: %v", err)
	}
	if n := relations(); n != 0 {
		t.Fatalf("InitRun created %d relations", n)
	}

	lock, err := AcquireRunLock(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := MigrateOperationalSchema(ctx, pool, lock, true, nil); err != nil {
		t.Fatal(err)
	}
	lock.Release(ctx)
	// As if a later migration had removed the index.
	if _, err := pool.Exec(ctx, `DROP INDEX magnetico_migration.retry_attempts_by_run`); err != nil {
		t.Fatal(err)
	}
	before := relations()
	if _, err := InitRun(ctx, pool, initInputForTest(t)); err != nil {
		t.Fatal(err)
	}
	if after := relations(); after != before {
		t.Fatalf("InitRun changed the relations: %d -> %d", before, after)
	}

	// A schema whose migrations are not all applied is refused.
	if _, err := pool.Exec(ctx, `DELETE FROM magnetico_migration.progress; DROP TABLE magnetico_migration.schema_migrations`); err != nil {
		t.Fatal(err)
	}
	if _, err := InitRun(ctx, pool, initInputForTest(t)); !errors.Is(err, ErrRunStateCorrupt) {
		t.Fatalf("schema without history: %v", err)
	}
}
