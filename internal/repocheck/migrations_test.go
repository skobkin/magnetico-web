package repocheck

import (
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/testkit"
)

// migrationPackages finds every schema migrations package: a directory named
// migrations holding migrations.go.
func migrationPackages(t *testing.T) []string {
	t.Helper()
	root := testkit.ModuleRoot(t)
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", ".superpowers", ".claude", "third_party", "dist", "node_modules":
				return filepath.SkipDir
			}
			if d.Name() == "migrations" {
				if _, err := os.Stat(filepath.Join(path, "migrations.go")); err == nil {
					dirs = append(dirs, path)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(dirs) != 5 {
		t.Fatalf("found %d migrations packages, expected 5 (one per schema): %v", len(dirs), dirs)
	}
	sort.Strings(dirs)
	return dirs
}

func migrationFiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "2*.go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("%s has no migration file", dir)
	}
	return files
}

// allowedImports are what a migration file may import besides the standard
// library.
var allowedImports = map[string]bool{
	"github.com/jackc/pgx/v5":                             true,
	"github.com/jackc/pgx/v5/pgconn":                      true,
	"github.com/skobkin/magnetico-web/internal/schemamig": true,
}

// allowedHelpers are the frozen schemamig helpers (D12) and the fields of Def.
var allowedHelpers = map[string]bool{
	"Def": true, "SQL": true, "Irreversible": true, "Func": true,
	"ID": true, "Description": true, "Up": true, "Down": true, "DataLoss": true,
}

// TestMigrationFilesReferOnlyToThemselves type-checks every migrations package
// and proves that each migration file refers only to its own declarations,
// the standard library, pgx/pgconn and the frozen schemamig helpers (plus the
// package's register function). A migration that read another package's
// definitions (opstats.WindowMetricNames, a DDL list) could change behaviour
// without changing its file, and so without changing its checksum.
func TestMigrationFilesReferOnlyToThemselves(t *testing.T) {
	// The source importer reads build.Default, whose CgoEnabled ignores whether a
	// C compiler exists (the go command turns cgo off without one, as in the
	// alpine CI image), and would run cgo on net. Type-check the pure-Go variant:
	// it does not depend on the machine, and no migration file uses cgo.
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	t.Cleanup(func() { build.Default.CgoEnabled = cgo })
	for _, dir := range migrationPackages(t) {
		fset := token.NewFileSet()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var files []*ast.File
		for _, e := range entries {
			n := e.Name()
			if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
		pkg, err := conf.Check(dir, fset, files, info)
		if err != nil {
			t.Fatalf("type-checking %s: %v", dir, err)
		}
		for _, f := range files {
			name := filepath.Base(fset.Position(f.Pos()).Filename)
			if !strings.HasPrefix(name, "2") {
				continue
			}
			for _, imp := range f.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				if !allowedImports[p] && strings.Contains(strings.SplitN(p, "/", 2)[0], ".") {
					t.Errorf("%s imports %s", name, p)
				}
			}
			for id, obj := range info.Uses {
				if fset.Position(id.Pos()).Filename != fset.Position(f.Pos()).Filename || obj.Pkg() == nil {
					continue // another file, or a predeclared identifier
				}
				switch {
				case obj.Pkg() == pkg:
					if obj.Parent() == pkg.Scope() && fset.Position(obj.Pos()).Filename != fset.Position(f.Pos()).Filename && obj.Name() != "register" {
						t.Errorf("%s refers to %s, declared in another file of its package", name, obj.Name())
					}
				case obj.Pkg().Path() == "github.com/skobkin/magnetico-web/internal/schemamig":
					if !allowedHelpers[obj.Name()] {
						t.Errorf("%s uses schemamig.%s; only Def, SQL, Irreversible and Func are frozen helpers", name, obj.Name())
					}
				case allowedImports[obj.Pkg().Path()] || !strings.Contains(strings.SplitN(obj.Pkg().Path(), "/", 2)[0], "."):
				default:
					t.Errorf("%s refers to %s.%s", name, obj.Pkg().Path(), obj.Name())
				}
			}
		}
	}
}

// TestMigrationFilesBuildOnEveryPlatform: a description ending in a GOOS or
// GOARCH word (_linux, _arm64) or in _test would turn the file name into a
// build constraint, and a //go:build line would do the same.
func TestMigrationFilesBuildOnEveryPlatform(t *testing.T) {
	platforms := [][2]string{{"linux", "amd64"}, {"linux", "arm64"}, {"darwin", "arm64"}, {"windows", "amd64"}, {"freebsd", "amd64"}, {"linux", "riscv64"}}
	for _, dir := range migrationPackages(t) {
		for _, path := range migrationFiles(t, dir) {
			name := filepath.Base(path)
			if strings.HasSuffix(name, "_test.go") {
				t.Errorf("%s is a test file name", name)
			}
			// The one allowed constraint: the test-only synthetic migrations,
			// which schemamig ignores in every build that does not compile them.
			if raw, err := os.ReadFile(path); err == nil && strings.HasPrefix(string(raw), "//go:build ") {
				if !strings.HasPrefix(string(raw), "//go:build schemamig_synthetic\n") || !strings.Contains(name, "__synthetic_e2e_") {
					t.Errorf("%s has a build constraint; only the test-only synthetic migrations may (//go:build schemamig_synthetic)", name)
				}
				continue
			}
			for _, p := range platforms {
				ctx := build.Default
				ctx.GOOS, ctx.GOARCH = p[0], p[1]
				ctx.BuildTags = nil
				ok, err := ctx.MatchFile(dir, name)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					t.Errorf("%s is not built on %s/%s", name, p[0], p[1])
				}
			}
		}
	}
}

// exactVerifiers are the 0.8.0-rc2 exact-structure verifiers that ran at every
// start. Plan §10: a migrated schema must never be rejected afterwards by one
// of them, so production code keeps none of them; they live on only as the
// frozen adoption verifiers (migrations/rc2verify.go) and as test oracles.
var exactVerifiers = map[string][]string{
	"persistence":             {"VerifySchema"},
	"internal/ingest/pgqueue": {"VerifySchema", "verifySchema", "verifyCrawlers", "verifyVersion"},
	"internal/opstats":        {"Verify", "verify"},
	"internal/web/webschema":  {"Verify", "VerifyIn", "inspect"},
}

func TestProductionCodeCallsNoExactVerifier(t *testing.T) {
	files := productionGoFiles(t)
	for _, sf := range files {
		dir := filepath.ToSlash(filepath.Dir(sf.rel))
		forbidden, own := exactVerifiers[dir]
		ast.Inspect(sf.file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if own && x.Recv == nil {
					for _, name := range forbidden {
						if x.Name.Name == name {
							t.Errorf("%s declares %s, an exact RC2 verifier (keep it in a _test.go oracle or the frozen migrations/rc2verify.go)", sf.rel, name)
						}
					}
				}
			case *ast.SelectorExpr:
				pkg, ok := x.X.(*ast.Ident)
				if !ok {
					return true
				}
				for d, names := range exactVerifiers {
					if pkg.Name != filepath.Base(d) {
						continue
					}
					for _, name := range names {
						if x.Sel.Name == name {
							t.Errorf("%s calls %s.%s, an exact RC2 verifier", sf.rel, pkg.Name, name)
						}
					}
				}
			}
			return true
		})
	}
}
