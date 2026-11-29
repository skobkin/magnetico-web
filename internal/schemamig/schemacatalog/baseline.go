package schemacatalog

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/format"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RC2Tag is the commit the frozen baselines were rendered from.
const RC2Tag = "0.8.0-rc2 (e73dfb3f)"

// Digest is the SHA-256 of rendered DDL statements (joined by "\n;\n"),
// pinned in each baseline's test next to the file checksum.
func Digest(statements []string) string {
	sum := sha256.Sum256([]byte(strings.Join(statements, "\n;\n")))
	return hex.EncodeToString(sum[:])
}

// RenderBaseline renders the frozen baseline migration file of one schema.
func RenderBaseline(id, description, schema string, statements []string) ([]byte, error) {
	var b bytes.Buffer
	fmt.Fprintf(&b, `package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// The 0.8.0-rc2 baseline of the %s schema: the DDL that release created,
// fully expanded, rendered once from %s by the rc2gen generator
// (docs/wip/10-automatic-schema-migrations-plan.md §4). It refers to no living
// Go definition. Published migrations are immutable: never edit or regenerate
// this file; a change is a new migration.
var _ = register(schemamig.Def{
	ID:          %q,
	Description: %q,
	Up: schemamig.SQL(
`, schema, RC2Tag, id, description)
	for _, s := range statements {
		if strings.Contains(s, "`") {
			return nil, fmt.Errorf("statement contains a backquote: %.40s", s)
		}
		fmt.Fprintf(&b, "\t\t`%s`,\n", s)
	}
	fmt.Fprintf(&b, `	),
	Down: schemamig.Irreversible("the 0.8.0-rc2 baseline is the oldest supported structure; "+
		"`+"`magnetico migrate schema down --drop-history --schema %s`"+` removes the history for a return to 0.8.0-rc2"),
})
`, schema)
	return format.Source(b.Bytes())
}

// Generate writes the frozen baseline file `<dir>/<baseline>.go` and the
// catalog snapshot `<dir>/testdata/rc2_catalog_<schema>.json` of a schema the
// caller has just initialised with the RC2 code on conn, and returns the DDL
// digest to pin. It is used only by the rc2gen generators, once.
func Generate(ctx context.Context, conn *pgx.Conn, dir, schema, description string, statements []string) (string, error) {
	id := "2026_11_28_161112__rc2_baseline_" + schema
	src, err := RenderBaseline(id, description, schema, statements)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, id+".go"), src, 0o644); err != nil { //nolint:gosec // G306: a source file
		return "", err
	}
	cat, err := Capture(ctx, conn, schema, nil)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "testdata", "rc2_catalog_"+schema+".json"), cat.JSON(), 0o644); err != nil { //nolint:gosec // G306: test data
		return "", err
	}
	return Digest(statements), nil
}
