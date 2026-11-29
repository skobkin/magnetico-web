package schemacatalog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

// CheckChecksums compares dir/checksums.txt with the set: one line per
// migration, in order, carrying the checksum of the embedded file.
func CheckChecksums(t *testing.T, set *schemamig.Set, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	sc := bufio.NewScanner(bytes.NewReader(raw))
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	ms := set.Migrations()
	if len(lines) != len(ms) {
		t.Fatalf("checksums.txt has %d lines, the set has %d migrations: append the new migration's line", len(lines), len(ms))
	}
	for i, m := range ms {
		want := m.ID() + " " + hex.EncodeToString(set.Checksum(m.ID()))
		if lines[i] != want {
			t.Errorf("checksums.txt line %d is %q, the embedded file gives %q (published migrations are immutable)", i+1, lines[i], want)
		}
	}
}

// BaselineStatements reads the SQL literals of the baseline file's Up from its
// source (independent of the compiled code).
func BaselineStatements(t *testing.T, path string) []string {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		kv, ok := n.(*ast.KeyValueExpr)
		if !ok {
			return true
		}
		if k, ok := kv.Key.(*ast.Ident); !ok || k.Name != "Up" {
			return true
		}
		call, ok := kv.Value.(*ast.CallExpr)
		if !ok {
			t.Fatal("the baseline's Up is not a schemamig.SQL call")
		}
		for _, a := range call.Args {
			lit, ok := a.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Fatal("the baseline's Up has a non-literal statement")
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return false
	})
	if len(out) == 0 {
		t.Fatal("no baseline statement found")
	}
	return out
}

// CheckBaselineCatalog creates the schema from the baseline alone in the
// empty database dsn and compares its catalog with the pinned RC2 snapshot.
// knownDiffs lists, per server major version, the snapshot lines that differ
// purely because of the server version (none is ignored wholesale).
func CheckBaselineCatalog(t *testing.T, dsn string, set *schemamig.Set, snapshot string, knownDiffs map[int][]string) {
	t.Helper()
	ctx := context.Background()
	base, ok := set.Through(set.Spec().Baseline)
	if !ok {
		t.Fatal("no baseline")
	}
	o := schemamig.Options{AppVersion: "test", Create: true}
	if _, err := schemamig.Migrate(ctx, dsn, []*schemamig.Set{base}, o); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	got, err := Capture(ctx, conn, set.Schema(), Exclude{"schema_migrations": true})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	want, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	var major int
	if err := conn.QueryRow(ctx, `SELECT current_setting('server_version_num')::int / 10000`).Scan(&major); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{}
	for _, d := range knownDiffs[major] {
		allowed[d] = true
	}
	for _, d := range Diff(want, got) {
		if !allowed[d] {
			t.Errorf("the baseline differs from the pinned RC2 catalog on PostgreSQL %d: %s", major, d)
		}
	}
}
