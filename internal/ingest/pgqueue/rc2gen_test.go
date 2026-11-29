//go:build rc2gen

package pgqueue

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
	"github.com/skobkin/magnetico-web/persistence"
)

// TestGenerateRC2Baseline is the one-off generator of the frozen
// magnetico_ingest baseline (plan §4), run once on a tree whose schema code
// is identical to 0.8.0-rc2 (e73dfb3f). Never run it again.
func TestGenerateRC2Baseline(t *testing.T) {
	stmts := append(append([]string{}, schemaStatements...),
		fmt.Sprintf(`INSERT INTO magnetico_ingest.ingest_version (version) VALUES (%d)`, SchemaVersion))
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	if err := persistence.InitSchema(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	if err := InitSchema(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	digest, err := schemacatalog.Generate(ctx, conn, "migrations", "magnetico_ingest",
		"0.8.0-rc2 baseline of the magnetico_ingest schema", stmts)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RC2 DDL digest magnetico_ingest %s", digest)
}
