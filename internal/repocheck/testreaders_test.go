package repocheck

import (
	"bufio"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/testkit"
)

// A pull request tests only the packages ci/affected finds. Imports show most of that;
// ci/test-readers.txt declares the rest: tests that read files outside their own
// directory, and tests that build a binary. This check keeps the declaration from
// drifting: a test file that reaches outside its directory (a "../" path or the module
// root) with a file-system or process call, or that runs `go build`, must belong to a
// package the readers file names. A test file that runs `go list` inspects an import
// graph that the package's own imports do not show: its package must be @always, or the
// tests of an @binary (the graph of that binary). It is a heuristic: it finds the
// package, and the author then lists the files it reads.
func TestTestReadersAreDeclared(t *testing.T) {
	root := testkit.ModuleRoot(t)
	declared, binaries, graph := readersDeclared(t, filepath.Join(root, "ci", "test-readers.txt"))

	outside := regexp.MustCompile(`"\.\./|"\.\."[,)]|ModuleRoot\(`)
	call := regexp.MustCompile(`\b(ReadFile|ReadDir|Stat|Lstat|Walk|WalkDir|Open|Abs|Command|Glob|ModuleRoot)\(|\.Dir = `)
	build := regexp.MustCompile(`exec\.Command\("go", "build"`)
	goCmd := regexp.MustCompile(`exec\.Command(Context)?\((ctx, )?"go"`)
	list := regexp.MustCompile(`"list"`)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			n := d.Name()
			if rel != "." && (strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || n == "testdata" || n == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, "_test.go") {
			return nil
		}
		pkg := filepath.ToSlash(filepath.Dir(rel))
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		runsGo, listAt := false, 0
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			runsGo = runsGo || goCmd.MatchString(line)
			if listAt == 0 && list.MatchString(line) {
				listAt = n
			}
			if outside.MatchString(line) && call.MatchString(line) && !declared[pkg] {
				t.Errorf("%s:%d reads outside its directory, and ci/test-readers.txt does not name %s:\n\t%s", rel, n, pkg, strings.TrimSpace(line))
			}
			if build.MatchString(line) && !binaries[pkg] && !declared[pkg] {
				t.Errorf("%s:%d builds a binary, and ci/test-readers.txt has no @binary line for %s:\n\t%s", rel, n, pkg, strings.TrimSpace(line))
			}
		}
		if runsGo && listAt > 0 && !graph[pkg] {
			t.Errorf("%s:%d runs go list, and ci/test-readers.txt neither has %s as @always nor as the tests of an @binary", rel, listAt, pkg)
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}

// readersDeclared returns the packages ci/test-readers.txt names (as readers, @always or
// @binary tests), the @binary tests, and the packages selected by the import graph rather
// than by their own imports (@always and the @binary tests).
func readersDeclared(t *testing.T, name string) (declared, binaries, graph map[string]bool) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	declared, binaries, graph = map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		switch {
		case len(f) < 2 || f[0] == "@all":
		case f[0] == "@binary" && len(f) > 2:
			for _, p := range f[2:] {
				declared[p], binaries[p], graph[p] = true, true, true
			}
		case f[0] == "@always":
			for _, p := range f[1:] {
				declared[p], graph[p] = true, true
			}
		default:
			for _, p := range f[1:] {
				declared[p] = true
			}
		}
	}
	for p := range declared {
		if _, err := os.Stat(filepath.Join(testkit.ModuleRoot(t), filepath.FromSlash(p))); err != nil {
			t.Errorf("ci/test-readers.txt names %s, which does not exist", p)
		}
	}
	return declared, binaries, graph
}

// The real selection, on the real tree and readers file: what a pull request's test step
// runs (ci/affected) and whether migration-e2e runs (ci/affected -has ./internal/e2e/cli).
// The layering checks that ask go list for an import graph run for every change; the
// migration end-to-end tests run for a change to anything the binary is built from, and
// whenever the selection cannot tell.
func TestAffectedSelectsTheGraphChecksAndTheMigrationTests(t *testing.T) {
	root := testkit.ModuleRoot(t)
	bin := filepath.Join(t.TempDir(), "affected")
	if out, err := exec.Command("go", "build", "-o", bin, filepath.Join(root, "ci", "affected")).CombinedOutput(); err != nil {
		t.Fatalf("go build ./ci/affected: %v\n%s", err, out)
	}
	run := func(changed []string, args ...string) []string {
		t.Helper()
		list := filepath.Join(t.TempDir(), "changed")
		if changed != nil {
			if err := os.WriteFile(list, []byte(strings.Join(changed, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command(bin, append([]string{"-changed", list}, args...)...)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("ci/affected %v on %v: %v", args, changed, err)
		}
		return strings.Fields(string(out))
	}
	for _, f := range []string{"internal/crawler/client.go", "internal/crawler/logger_test.go", "docs/crawler.md", "internal/web/ui/static/admin.css"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f))); err != nil {
			t.Fatalf("the cases need %s: %v", f, err)
		}
	}
	for _, c := range []struct {
		name      string
		changed   []string
		migration string
	}{
		{"code the binary is built from", []string{"internal/crawler/client.go"}, "run"},
		{"an asset the binary embeds", []string{"internal/web/ui/static/admin.css"}, "run"},
		{"another package's test", []string{"internal/crawler/logger_test.go"}, "skip"},
		{"a document", []string{"docs/crawler.md"}, "skip"},
		{"no list", nil, "run"},
	} {
		pkgs := run(c.changed)
		sel := map[string]bool{}
		for _, p := range pkgs {
			sel[p] = true
		}
		for _, want := range []string{"./internal/web", "./internal/ingest/stats", "./internal/repocheck"} {
			if !sel[want] && !sel["./..."] {
				t.Errorf("%s: the selection %v lacks %s", c.name, pkgs, want)
			}
		}
		if got := run(c.changed, "-has", "./internal/e2e/cli"); len(got) != 1 || got[0] != c.migration {
			t.Errorf("%s: ci/affected -has ./internal/e2e/cli = %v, want %s", c.name, got, c.migration)
		}
	}
}
