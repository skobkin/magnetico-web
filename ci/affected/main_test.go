package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture writes a small module:
//
//	lib        code (embeds static/), imported by app's code and by tool's tests only
//	app        imports lib; imported by cmd/bin
//	cmd/bin    a main package, built by e2e's tests
//	e2e        test-only package that builds cmd/bin
//	tool       imports lib in its tests only
//	other      unrelated
//	tagged     only build-constrained files: no package for go test
func fixture(t *testing.T, readers string) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod":               "module example.test/m\n\ngo 1.22\n",
		"lib/lib.go":           "package lib\n\nimport _ \"embed\"\n\n//go:embed static\nvar S string\n",
		"lib/static/a.js":      "x",
		"lib/lib_test.go":      "package lib\n",
		"lib/testdata/in.txt":  "x",
		"app/app.go":           "package app\n\nimport _ \"example.test/m/lib\"\n",
		"cmd/bin/main.go":      "package main\n\nimport _ \"example.test/m/app\"\n\nfunc main() {}\n",
		"e2e/e2e_test.go":      "package e2e\n",
		"tool/tool.go":         "package tool\n",
		"tool/tool_test.go":    "package tool\n\nimport _ \"example.test/m/lib\"\n",
		"other/other.go":       "package other\n",
		"tagged/x.go":          "//go:build never\n\npackage tagged\n",
		"docs/guide.md":        "x",
		".hidden/skip/skip.go": "package skip\n",
		"readers.txt":          readers,
	}
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const readers = `# test
@all go.mod
@always other
@binary cmd/bin e2e
docs/**   tool
`

func run(t *testing.T, root string, changed ...string) (string, string) {
	t.Helper()
	list := filepath.Join(t.TempDir(), "changed")
	if changed != nil {
		if err := os.WriteFile(list, []byte(strings.Join(changed, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	pkgs, why := affected(root, list, filepath.Join(root, "readers.txt"))
	return strings.Join(pkgs, " "), why
}

func TestAffected(t *testing.T) {
	root := fixture(t, readers)
	for _, c := range []struct {
		name    string
		changed []string
		want    string
	}{
		// Code: its importers (in code, transitively, and in tests), the binary's tests.
		{"code", []string{"lib/lib.go"}, "./app ./cmd/bin ./e2e ./lib ./other ./tool"},
		// An embedded file is code.
		{"embedded", []string{"lib/static/a.js"}, "./app ./cmd/bin ./e2e ./lib ./other ./tool"},
		// A test file, or testdata that is not embedded: the package's own tests only.
		{"test file", []string{"lib/lib_test.go"}, "./lib ./other"},
		{"testdata", []string{"lib/testdata/in.txt"}, "./lib ./other"},
		// A package imported only by tests: no propagation past the test importer.
		{"tool code", []string{"tool/tool.go"}, "./other ./tool"},
		// A reader pattern: that package's tests only, not its importers.
		{"reader", []string{"docs/guide.md"}, "./other ./tool"},
		// Only the binary's own code: the binary's tests.
		{"main", []string{"cmd/bin/main.go"}, "./cmd/bin ./e2e ./other"},
		// A package go test does not see is not listed, but its directory still counts.
		{"tagged", []string{"tagged/x.go"}, "./other"},
	} {
		got, why := run(t, root, c.changed...)
		if got != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, got, why, c.want)
		}
	}
}

func TestAffectedFailsSafe(t *testing.T) {
	root := fixture(t, readers)
	for _, c := range []struct {
		name    string
		changed []string
	}{
		{"no list", nil},
		{"empty list", []string{""}},
		{"@all", []string{"go.mod"}},
		{"unknown file", []string{"lib/lib.go", "README.md"}},
		{"a hidden directory is no package", []string{".hidden/skip/skip.go"}},
		{"the tool itself", []string{"ci/affected/main.go"}},
	} {
		if got, why := run(t, root, c.changed...); got != "./..." {
			t.Errorf("%s: %s (%s), want ./...", c.name, got, why)
		}
	}
	bad := fixture(t, "@nonsense x\n")
	if got, _ := run(t, bad, "lib/lib.go"); got != "./..." {
		t.Errorf("an unreadable readers file: %s, want ./...", got)
	}
}

// -has: a step that runs part of a package's tests (migration-e2e: part of
// internal/e2e/cli) follows the same selection, and runs whenever the selection cannot tell.
func TestHas(t *testing.T) {
	root := fixture(t, readers)
	for _, c := range []struct {
		name    string
		changed []string
		want    bool
	}{
		{"what the binary is built from", []string{"lib/lib.go"}, true},
		{"an embedded file of it", []string{"lib/static/a.js"}, true},
		{"the package's own test file", []string{"e2e/e2e_test.go"}, true},
		{"another package's test", []string{"lib/lib_test.go"}, false},
		{"a document", []string{"docs/guide.md"}, false},
		{"code the binary is not built from", []string{"tool/tool.go"}, false},
		{"no list", nil, true},
		{"an unknown file", []string{"README.md"}, true},
		{"the tool itself", []string{"ci/affected/main.go"}, true},
	} {
		list := filepath.Join(t.TempDir(), "changed")
		if c.changed != nil {
			if err := os.WriteFile(list, []byte(strings.Join(c.changed, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		pkgs, why := affected(root, list, filepath.Join(root, "readers.txt"))
		for _, name := range []string{"e2e", "./e2e", "./e2e/"} {
			if got := includes(pkgs, name); got != c.want {
				t.Errorf("%s: includes(%v, %s) = %v (%s), want %v", c.name, pkgs, name, got, why, c.want)
			}
		}
	}
}

func TestGlob(t *testing.T) {
	for _, c := range []struct {
		pattern, path string
		want          bool
	}{
		{"*", "README.md", true},
		{"*", "docs/a.md", false},
		{"docs/**", "docs/wip/x/y.md", true},
		{"internal/**.go", "internal/web/admin/x.go", true},
		{"internal/**.go", "internal/web/admin/x.js", false},
		{"third_party/uplot-*/**", "third_party/uplot-1.6.32/LICENSE", true},
		{"ci/*.sh", "ci/sub/x.sh", false},
		{"a?c", "abc", true},
		{"a.c", "abc", false},
	} {
		if got := glob(c.pattern).MatchString(c.path); got != c.want {
			t.Errorf("%s ~ %s = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}
