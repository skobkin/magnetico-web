package schemacatalog

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

// CheckChecksums compares dir/checksums.txt with the set: one line per
// migration, in order, carrying the checksum of its source file in dir (the
// embedded file; the same CRLF → LF normalisation as the runner).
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
		want := m.ID() + " " + hex.EncodeToString(fileChecksum(t, dir, m.ID()))
		if lines[i] != want {
			t.Errorf("checksums.txt line %d is %q, the embedded file gives %q (published migrations are immutable)", i+1, lines[i], want)
		}
	}
}

func fileChecksum(t *testing.T, dir, id string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, id+".go"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))
	return sum[:]
}

// BaselineSet is set reduced to its baseline, as a release without any later
// migration had it: the same schema description, identifier, description and
// statements, and the checksum of the baseline's source file in dir.
func BaselineSet(t *testing.T, set *schemamig.Set, dir string) *schemamig.Set {
	t.Helper()
	id := set.Spec().Baseline
	m, ok := set.Lookup(id)
	if !ok {
		t.Fatal("no baseline")
	}
	raw, err := os.ReadFile(filepath.Join(dir, id+".go"))
	if err != nil {
		t.Fatal(err)
	}
	base, err := schemamig.NewSet(set.Spec(), fstest.MapFS{id + ".go": {Data: raw}}, []schemamig.Def{{
		ID: id, Description: m.Description(), Up: schemamig.Func(m.Up),
		Down: schemamig.Irreversible("the 0.8.0-rc2 baseline is the oldest supported structure"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	return base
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

// CheckBaselineCatalog creates the schema from the baseline alone (BaselineSet,
// run from the migrations package's directory) in the empty database dsn and
// compares its catalog with the pinned RC2 snapshot.
// knownDiffs lists, per server major version, the snapshot lines that differ
// purely because of the server version (none is ignored wholesale).
func CheckBaselineCatalog(t *testing.T, dsn string, set *schemamig.Set, snapshot string, knownDiffs map[int][]string) {
	t.Helper()
	ctx := context.Background()
	base := BaselineSet(t, set, ".")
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

// Verifier is a schema's frozen RC2 verifier.
type Verifier func(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error

// CheckVerifierIsStrict creates the schema from its baseline alone (BaselineSet,
// run from the migrations package's directory) in the empty database dsn,
// checks that verify accepts it (RC2IgnoreHistory with the history, RC2Adopt
// without it) and refuses the history table in RC2Adopt mode, and that it
// refuses each mutation (SQL, run in a rolled-back transaction) in both modes.
func CheckVerifierIsStrict(t *testing.T, dsn string, set *schemamig.Set, verify Verifier, mutations map[string]string) {
	t.Helper()
	ctx := context.Background()
	base := BaselineSet(t, set, ".")
	if _, err := schemamig.Migrate(ctx, dsn, []*schemamig.Set{base}, schemamig.Options{AppVersion: "test", Create: true}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	run := func(name string, mode schemamig.RC2Mode, mutation string, wantOK bool) {
		t.Helper()
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if mode == schemamig.RC2Adopt && name != "history table" {
			if _, err := tx.Exec(ctx, `DROP TABLE `+set.Schema()+`.schema_migrations`); err != nil {
				t.Fatal(err)
			}
		}
		if mutation != "" {
			if _, err := tx.Exec(ctx, mutation); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		err = verify(ctx, tx, mode)
		switch {
		case wantOK && err != nil:
			t.Errorf("%s (mode %d): the RC2 structure is refused: %v", name, mode, err)
		case !wantOK && err == nil:
			t.Errorf("%s (mode %d): accepted", name, mode)
		}
	}
	run("baseline", schemamig.RC2IgnoreHistory, "", true)
	run("baseline", schemamig.RC2Adopt, "", true)
	run("history table", schemamig.RC2Adopt, "", false)
	for name, m := range mutations {
		run(name, schemamig.RC2IgnoreHistory, m, false)
		run(name, schemamig.RC2Adopt, m, false)
	}
}
