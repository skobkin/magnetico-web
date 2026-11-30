// Command affected prints the Go packages whose tests a pull request can affect, one
// ./path per line, or the single line ./... when it cannot tell.
//
//	go run ./ci/affected [-changed .git/ci-changed-files] [-readers ci/test-readers.txt] [-has PKG]
//
// With -has, it prints "run" when the selection includes the package PKG (./... included
// every package) and "skip" otherwise: a step that runs part of PKG's tests asks this, so
// that it follows the same selection as the test step.
//
// The changed files are the list merge-target writes (the pull request's merged state
// against its target). A changed file affects:
//   - the package of the nearest directory above it that holds Go files: its tests always;
//     and when the file is the package's code (a non-test .go file, or a file it embeds),
//     every package that imports it, in its code or its tests, transitively, and the tests
//     that build a binary (@binary) from any of them;
//   - the packages ci/test-readers.txt lists for a pattern it matches (tests that read
//     files outside their own directory: documents, other packages' testdata, vendored
//     licences, whole-tree scans): their own tests only, since their code did not change.
//
// @always packages are added whenever anything changed.
//
// Fail-safe: no list or an empty one, an unreadable readers file, a file that matches an
// @all pattern, and a file that is neither in a Go package nor matched by a reader pattern
// all print ./... . The reason goes to stderr. It is CI tooling: standard library only, and
// it reads the source tree as `go test` sees it (the default build context, no tags)
// without downloading a module.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

func main() {
	changed := flag.String("changed", ".git/ci-changed-files", "the list of changed files, one path per line")
	readers := flag.String("readers", "ci/test-readers.txt", "the readers file")
	root := flag.String("root", ".", "the module root")
	has := flag.String("has", "", "print run or skip: whether the selection includes this package")
	flag.Parse()
	pkgs, why := affected(*root, *changed, *readers)
	fmt.Fprintln(os.Stderr, "affected:", why)
	if *has != "" {
		if includes(pkgs, *has) {
			fmt.Println("run")
		} else {
			fmt.Println("skip")
		}
		return
	}
	for _, p := range pkgs {
		fmt.Println(p)
	}
}

// all is the answer when the tool cannot tell.
var all = []string{"./..."}

// includes reports whether a selection tests the package pkg (a path from the module
// root, with or without the leading ./): every selection that cannot tell (./...) does.
func includes(pkgs []string, pkg string) bool {
	pkg = "./" + strings.TrimPrefix(path.Clean(strings.TrimPrefix(pkg, "./")), "./")
	for _, p := range pkgs {
		if p == "./..." || p == pkg {
			return true
		}
	}
	return false
}

type rule struct {
	pattern *regexp.Regexp
	raw     string
	pkgs    []string
}

type config struct {
	readers []rule
	all     []*regexp.Regexp
	always  []string
	binary  map[string][]string // main package -> test packages that build it
}

func affected(root, changedPath, readersPath string) ([]string, string) {
	changed, err := readLines(changedPath)
	if err != nil || len(changed) == 0 {
		return all, "no list of changed files: every package"
	}
	cfg, err := loadConfig(readersPath)
	if err != nil {
		return all, fmt.Sprintf("readers file: %v: every package", err)
	}
	mod, err := modulePath(filepath.Join(root, "go.mod"))
	if err != nil {
		return all, fmt.Sprintf("go.mod: %v: every package", err)
	}
	g, err := loadGraph(root, mod)
	if err != nil {
		return all, fmt.Sprintf("source tree: %v: every package", err)
	}

	hit := map[string]bool{}  // packages whose tests run
	code := map[string]bool{} // packages whose code changed
	for _, f := range changed {
		f = path.Clean(filepath.ToSlash(f))
		if f == "ci/affected" || strings.HasPrefix(f, "ci/affected/") || f == readersPath {
			return all, f + " (the tool itself) changed: every package"
		}
		for _, re := range cfg.all {
			if re.MatchString(f) {
				return all, f + " changed: every package"
			}
		}
		matched := false
		if p, ok := g.nearest(f); ok {
			hit[p], matched = true, true
			if g.isCode(p, f) {
				code[p] = true
			}
		}
		for _, r := range cfg.readers {
			if r.pattern.MatchString(f) {
				for _, p := range r.pkgs {
					hit[p] = true
				}
				matched = true
			}
		}
		if !matched {
			return all, f + " is in no Go package and no reader pattern matches it: every package"
		}
	}

	// A package whose code imports a changed one is built from changed code: its tests run
	// and its own importers are affected in turn. A package that imports it only in its
	// tests is a leaf: its tests run, its code did not change. A binary's tests run when
	// anything the binary is built from changed.
	codeImporters, testImporters := map[string][]string{}, map[string][]string{}
	for p, n := range g.pkgs {
		for _, imp := range n.imports {
			codeImporters[imp] = append(codeImporters[imp], p)
		}
		for _, imp := range n.testImports {
			testImporters[imp] = append(testImporters[imp], p)
		}
	}
	for _, p := range cfg.always {
		hit[p] = true
	}
	queue := make([]string, 0, len(code))
	for p := range code {
		hit[p] = true
		queue = append(queue, p)
	}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, q := range codeImporters[p] {
			hit[q] = true
			if !code[q] {
				code[q] = true
				queue = append(queue, q)
			}
		}
		for _, q := range testImporters[p] {
			hit[q] = true
		}
	}
	for main, tests := range cfg.binary {
		for p := range g.buildDeps(main) {
			if code[p] {
				for _, q := range tests {
					hit[q] = true
				}
				break
			}
		}
	}

	var out []string
	for p := range hit {
		if n, ok := g.pkgs[p]; ok && n.testable {
			out = append(out, "./"+p)
		}
	}
	sort.Strings(out)
	return out, fmt.Sprintf("%d changed files: %d packages", len(changed), len(out))
}

func readLines(name string) ([]string, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l != "" {
			out = append(out, l)
		}
	}
	return out, sc.Err()
}

// loadConfig reads the readers file: "PATTERN PACKAGE...", "@always PACKAGE...",
// "@binary MAIN PACKAGE..." and "@all PATTERN...". Comments start with #.
func loadConfig(name string) (config, error) {
	cfg := config{binary: map[string][]string{}}
	f, err := os.Open(name)
	if err != nil {
		return cfg, err
	}
	defer f.Close()
	return parseConfig(f)
}

func parseConfig(r io.Reader) (config, error) {
	cfg := config{binary: map[string][]string{}}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if i := strings.Index(line, "#"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 {
			return cfg, fmt.Errorf("line %d: %q needs a pattern or directive and at least one argument", n, line)
		}
		switch fields[0] {
		case "@always":
			cfg.always = append(cfg.always, fields[1:]...)
		case "@binary":
			if len(fields) < 3 {
				return cfg, fmt.Errorf("line %d: @binary needs a main package and its tests", n)
			}
			cfg.binary[fields[1]] = append(cfg.binary[fields[1]], fields[2:]...)
		case "@all":
			for _, p := range fields[1:] {
				cfg.all = append(cfg.all, glob(p))
			}
		default:
			if strings.HasPrefix(fields[0], "@") {
				return cfg, fmt.Errorf("line %d: unknown directive %s", n, fields[0])
			}
			cfg.readers = append(cfg.readers, rule{pattern: glob(fields[0]), raw: fields[0], pkgs: fields[1:]})
		}
	}
	return cfg, sc.Err()
}

// glob compiles a path pattern: ** matches anything (slashes included), * anything but a
// slash, ? one character but a slash.
func glob(p string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case p[i] == '*':
			b.WriteString("[^/]*")
		case p[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

func modulePath(gomod string) (string, error) {
	lines, err := readLines(gomod)
	if err != nil {
		return "", err
	}
	for _, l := range lines {
		if rest, ok := strings.CutPrefix(l, "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", errors.New("no module line")
}

type node struct {
	imports, testImports []string // module-local packages, as directories
	embeds               []string // the package's //go:embed patterns (code, not tests)
	testable             bool     // go test sees a package here
}

type graph struct {
	pkgs map[string]node // directory (slash-separated, relative to the root) -> package
	deps map[string]map[string]bool
}

// loadGraph reads every package directory as go test sees it: the directories ./...
// matches (no testdata, vendor, dot or underscore directories, no nested module), with the
// default build context.
func loadGraph(root, mod string) (*graph, error) {
	g := &graph{pkgs: map[string]node{}, deps: map[string]map[string]bool{}}
	ctx := build.Default
	ctx.Dir = root
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if rel != "." {
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" || name == "vendor" {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		hasGo, err := filepath.Glob(filepath.Join(p, "*.go"))
		if err != nil || len(hasGo) == 0 {
			return err
		}
		bp, err := ctx.ImportDir(p, 0)
		var noGo *build.NoGoError
		switch {
		case errors.As(err, &noGo):
			g.pkgs[rel] = node{} // Go files, all excluded by build constraints
			return nil
		case err != nil:
			return fmt.Errorf("%s: %w", rel, err)
		}
		local := func(list []string) []string {
			var out []string
			for _, imp := range list {
				if imp == mod {
					out = append(out, ".")
				} else if rest, ok := strings.CutPrefix(imp, mod+"/"); ok {
					out = append(out, rest)
				}
			}
			return out
		}
		g.pkgs[rel] = node{
			imports:     local(bp.Imports),
			testImports: local(append(append([]string(nil), bp.TestImports...), bp.XTestImports...)),
			embeds:      bp.EmbedPatterns,
			testable:    true,
		}
		return nil
	})
	return g, err
}

// nearest is the package of the closest directory at or above a file's directory that
// holds Go files: the file is its code, an embedded asset or its testdata.
func (g *graph) nearest(file string) (string, bool) {
	for dir := path.Dir(file); ; dir = path.Dir(dir) {
		if _, ok := g.pkgs[dir]; ok {
			return dir, true
		}
		if dir == "." || dir == "/" {
			return "", false
		}
	}
}

// isCode reports whether a changed file of package p is part of its code: a non-test .go
// file (or a deleted one), or a file its //go:embed patterns match. Test files, testdata
// that is not embedded and other files change only the package's own tests.
func (g *graph) isCode(p, file string) bool {
	rel := strings.TrimPrefix(file, p+"/")
	if p == "." {
		rel = file
	}
	if strings.HasSuffix(rel, "_test.go") {
		return false
	}
	if strings.HasSuffix(rel, ".go") && !strings.Contains(rel, "/") {
		return true // the package's own source (a .go file deeper down is data: testdata)
	}
	for _, pat := range g.pkgs[p].embeds {
		pat = strings.TrimPrefix(pat, "all:")
		if ok, _ := path.Match(pat, rel); ok || strings.HasPrefix(rel, pat+"/") {
			return true
		}
		// A pattern with a wildcard naming a directory (static/*): match the file's parents.
		for dir := path.Dir(rel); dir != "."; dir = path.Dir(dir) {
			if ok, _ := path.Match(pat, dir); ok {
				return true
			}
		}
	}
	return false
}

// buildDeps is the set of packages a main package is built from (code imports only),
// itself included.
func (g *graph) buildDeps(main string) map[string]bool {
	if d, ok := g.deps[main]; ok {
		return d
	}
	seen := map[string]bool{}
	var walk func(string)
	walk = func(p string) {
		if seen[p] {
			return
		}
		seen[p] = true
		for _, imp := range g.pkgs[p].imports {
			walk(imp)
		}
	}
	walk(main)
	g.deps[main] = seen
	return seen
}
