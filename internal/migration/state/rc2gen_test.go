//go:build rc2gen

package state

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
)

// TestGenerateRC2Baseline is the one-off generator of the frozen
// magnetico_migration baseline (plan §4): the schema InitRun creates on a
// fresh target (operational marker v2), without the run's progress row. Run
// once on a tree whose schema code is identical to 0.8.0-rc2 (e73dfb3f).
// Never run it again.
func TestGenerateRC2Baseline(t *testing.T) {
	stmts := append(append([]string{}, migrationSchemaDDL...), operationalSchemaV2DDL...)
	marker := strings.Replace(insertOperationalMarker, "VALUES ($1, $2)",
		fmt.Sprintf("VALUES (%s, %d)", pgtest.QuoteLiteral(OperationalSchemaComponent), OperationalSchemaVersion), 1)
	stmts = append(stmts, marker)
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	// InitRun's DDL part, verbatim (its progress insert is run data).
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		for _, s := range migrationSchemaDDL {
			if _, err := tx.Exec(ctx, s); err != nil {
				return err
			}
		}
		for _, s := range operationalSchemaV2DDL {
			if _, err := tx.Exec(ctx, s); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, insertOperationalMarker, OperationalSchemaComponent, OperationalSchemaVersion)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := schemacatalog.Generate(ctx, conn, "migrations", "magnetico_migration",
		"0.8.0-rc2 baseline of the magnetico_migration schema (operational marker v2)", stmts)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RC2 DDL digest magnetico_migration %s", digest)
}
