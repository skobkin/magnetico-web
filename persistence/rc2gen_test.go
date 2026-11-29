//go:build rc2gen

package persistence

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
)

// TestGenerateRC2Baseline is the one-off generator of the frozen magneticod
// baseline (plan §4). It was run once on a tree whose schema code is
// identical to 0.8.0-rc2 (e73dfb3f):
//
//	go test -tags rc2gen -run TestGenerateRC2Baseline -count=1 ./persistence
//
// Never run it again: the baseline and its catalog snapshot are frozen.
func TestGenerateRC2Baseline(t *testing.T) {
	stmts := []string{"CREATE EXTENSION IF NOT EXISTS pg_trgm"}
	for _, s := range schemaStatements {
		stmts = append(stmts, strings.Replace(s, "VALUES ($1)", fmt.Sprintf("VALUES (%d)", SchemaVersion), 1))
	}
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	if err := InitSchema(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	digest, err := schemacatalog.Generate(ctx, conn, "migrations", "magneticod",
		"0.8.0-rc2 baseline of the magneticod schema", stmts)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RC2 DDL digest magneticod %s", digest)
}
