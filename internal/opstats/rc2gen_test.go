//go:build rc2gen

package opstats

import (
	"bytes"
	"context"
	"fmt"
	"go/format"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
	"github.com/skobkin/magnetico-web/persistence"
)

// TestGenerateRC2Baseline is the one-off generator of the frozen
// magnetico_stats baseline (plan §4): every column RC2 generated from
// WindowMetrics, WindowSeconds and the table specifications is written out.
// It also writes the literal expectations of the frozen RC2 verifier. Run
// once on a tree whose schema code is identical to 0.8.0-rc2 (e73dfb3f).
// Never run it again.
func TestGenerateRC2Baseline(t *testing.T) {
	stmts := []string{"CREATE SCHEMA " + SchemaName}
	for _, tb := range tables {
		stmts = append(stmts, tb.ddl())
	}
	stmts = append(stmts,
		fmt.Sprintf(`INSERT INTO %s.stats_version (version) VALUES (%d)`, SchemaName, SchemaVersion),
		`INSERT INTO `+SchemaName+`.shared_state (id) VALUES (1)`)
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
	digest, err := schemacatalog.Generate(ctx, conn, "migrations", SchemaName,
		"0.8.0-rc2 baseline of the magnetico_stats schema", stmts)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RC2 DDL digest magnetico_stats %s", digest)

	var b bytes.Buffer
	b.WriteString(`package migrations

// rc2Tables is the literal structure the 0.8.0-rc2 statistics verifier
// expected, rendered once from 0.8.0-rc2 (e73dfb3f) by the rc2gen generator.
// Frozen: a later metric is a new migration, never an edit here.
var rc2Tables = []rc2Table{
`)
	for _, tb := range tables {
		fmt.Fprintf(&b, "\t{name: %q, pk: %#v, cols: []rc2Col{\n", tb.name, tb.pk)
		for _, c := range tb.cols {
			fmt.Fprintf(&b, "\t\t{%q, %q, %v},\n", c.name, c.typ, c.notNull)
		}
		b.WriteString("\t}},\n")
	}
	b.WriteString("}\n")
	src, err := format.Source(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("migrations/rc2_tables.go", src, 0o644); err != nil {
		t.Fatal(err)
	}
}
