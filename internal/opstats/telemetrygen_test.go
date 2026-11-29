//go:build telemetrygen

package opstats

import (
	"bytes"
	"fmt"
	"go/format"
	"os"
	"strings"
	"testing"
)

// TestGenerateTelemetryMigration is the one-off generator of the frozen
// crawler telemetry migration (docs/wip/11-crawler-telemetry-plan.md step 4):
// it renders the six tables from the living definitions (the telemetry
// inventory) as literal statements. Run once with
// MAGNETICO_TELEMETRY_MIGRATION_ID set; never again once the migration is
// published (published migrations are immutable).
func TestGenerateTelemetryMigration(t *testing.T) {
	id := os.Getenv("MAGNETICO_TELEMETRY_MIGRATION_ID")
	if id == "" {
		t.Fatal("set MAGNETICO_TELEMETRY_MIGRATION_ID")
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, `package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// Crawler telemetry (docs/specs/crawler-telemetry-v1.md §6): three
// time-series tables (minute, 5 minutes, hour), the per-crawler lock and
// receipt-diagnostics row, the deduplication sessions and the latest
// snapshot. Rendered once from the telemetry inventory by the telemetrygen
// generator; it refers to no living Go definition. Published migrations are
// immutable: never edit or regenerate this file; a change is a new migration.
var _ = register(schemamig.Def{
	ID:          %q,
	Description: "crawler telemetry tables",
	Up: schemamig.SQL(
`, id)
	for _, tb := range telemetryTables {
		ddl := tb.ddl()
		if strings.Contains(ddl, "`") {
			t.Fatal("a statement contains a backtick")
		}
		fmt.Fprintf(&b, "\t\t`%s`,\n", ddl)
	}
	b.WriteString("\t),\n\tDown: schemamig.SQL(\n")
	for i := len(telemetryTables) - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "\t\t`DROP TABLE %s.%s`,\n", SchemaName, telemetryTables[i].name)
	}
	b.WriteString("\t),\n\tDataLoss: \"drops every crawler telemetry sample, aggregate, session, state and latest snapshot\",\n})\n")
	src, err := format.Source(b.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("migrations/"+id+".go", src, 0o644); err != nil {
		t.Fatal(err)
	}
}
