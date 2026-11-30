package repocheck

import (
	"bufio"
	"io/fs"
	"os"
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
// package the readers file names. It is a heuristic: it finds the package, and the
// author then lists the files it reads.
func TestTestReadersAreDeclared(t *testing.T) {
	root := testkit.ModuleRoot(t)
	declared, binaries := readersDeclared(t, filepath.Join(root, "ci", "test-readers.txt"))

	outside := regexp.MustCompile(`"\.\./|"\.\."[,)]|ModuleRoot\(`)
	call := regexp.MustCompile(`\b(ReadFile|ReadDir|Stat|Lstat|Walk|WalkDir|Open|Abs|Command|Glob|ModuleRoot)\(|\.Dir = `)
	build := regexp.MustCompile(`exec\.Command\("go", "build"`)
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
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			if outside.MatchString(line) && call.MatchString(line) && !declared[pkg] {
				t.Errorf("%s:%d reads outside its directory, and ci/test-readers.txt does not name %s:\n\t%s", rel, n, pkg, strings.TrimSpace(line))
			}
			if build.MatchString(line) && !binaries[pkg] && !declared[pkg] {
				t.Errorf("%s:%d builds a binary, and ci/test-readers.txt has no @binary line for %s:\n\t%s", rel, n, pkg, strings.TrimSpace(line))
			}
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}

// readersDeclared returns the packages ci/test-readers.txt names (as readers, @always or
// @binary tests) and, separately, the @binary tests.
func readersDeclared(t *testing.T, name string) (declared, binaries map[string]bool) {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	declared, binaries = map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		switch {
		case len(f) < 2 || f[0] == "@all":
		case f[0] == "@binary" && len(f) > 2:
			for _, p := range f[2:] {
				declared[p], binaries[p] = true, true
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
	return declared, binaries
}
