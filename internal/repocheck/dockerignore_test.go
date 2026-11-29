package repocheck

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/testkit"
)

// The container image is built only on tags (release-docker), so a
// .dockerignore rule that drops a file the build reads surfaces only after a
// release tag: 0.8.0-rc3 failed because **/testdata removed the RC2 catalog
// snapshots that rc2verify.go embeds. These tests replay the build context
// filter on every event.

// imagePlatforms are the platforms release-docker (and rebuild-docker) build;
// the Dockerfile compiles them with CGO_ENABLED=0 and no build tags.
var imagePlatforms = []string{"linux/amd64", "linux/arm64"}

// imageBuildTarget is the package the Dockerfile compiles. The test refuses to
// run against a Dockerfile that no longer builds it, so a change of target
// cannot silently leave this check behind.
const imageBuildTarget = "./cmd/magnetico"

// dockerignoreRule is one .dockerignore line, compiled as Docker's
// moby/patternmatcher compiles it.
type dockerignoreRule struct {
	text      string
	exclusion bool // a "!" line: re-includes what earlier rules excluded
	re        *regexp.Regexp
}

// parseDockerignore follows moby/patternmatcher/ignorefile.ReadAll: comment
// lines start with '#', surrounding whitespace is trimmed, a leading '!' marks
// an exception, the pattern is cleaned and a leading '/' dropped. Character
// classes and escapes are rejected rather than half-supported: extend the
// matcher (and its table test) before using them.
func parseDockerignore(content string) ([]dockerignoreRule, error) {
	var rules []dockerignoreRule
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		exclusion := false
		if line[0] == '!' {
			exclusion = true
			line = strings.TrimSpace(line[1:])
			if line == "" {
				return nil, errors.New(`a lone "!" in .dockerignore`)
			}
		}
		pattern := path.Clean(line)
		if len(pattern) > 1 && pattern[0] == '/' {
			pattern = pattern[1:]
		}
		if strings.ContainsAny(pattern, `[]\`) {
			return nil, errors.New("pattern " + line + ": character classes and escapes are not supported by this check; extend parseDockerignore")
		}
		re, err := regexp.Compile(dockerignoreRegexp(pattern))
		if err != nil {
			return nil, err
		}
		rules = append(rules, dockerignoreRule{text: line, exclusion: exclusion, re: re})
	}
	return rules, nil
}

// dockerignoreRegexp translates a pattern the way patternmatcher does: "*"
// matches within one path element, "?" one non-separator character, "**"
// any number of elements (a trailing "**" anything at all, "**/" also zero
// elements).
func dockerignoreRegexp(pattern string) string {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		switch c := pattern[i]; {
		case c == '*' && i+1 < len(pattern) && pattern[i+1] == '*':
			i++
			if i+1 < len(pattern) && pattern[i+1] == '/' {
				i++
			}
			if i+1 == len(pattern) {
				b.WriteString(".*")
			} else {
				b.WriteString("(.*/)?")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return b.String()
}

// dockerignoreExcludes reports whether the build context leaves out file (a
// slash-separated path relative to the context root), following
// patternmatcher.MatchesOrParentMatches: a rule matches the file or any of its
// parent directories, and the last matching rule wins.
func dockerignoreExcludes(rules []dockerignoreRule, file string) bool {
	parents := strings.Split(path.Dir(file), "/")
	excluded := false
	for _, r := range rules {
		match := r.re.MatchString(file)
		if !match && path.Dir(file) != "." {
			for i := 1; i <= len(parents) && !match; i++ {
				match = r.re.MatchString(strings.Join(parents[:i], "/"))
			}
		}
		if match {
			excluded = !r.exclusion
		}
	}
	return excluded
}

func TestDockerignoreMatcher(t *testing.T) {
	rules, err := parseDockerignore(`
# comment
.git
/magnetico
**/*_test.go
**/testdata
!**/migrations/testdata/rc2_catalog_*.json
third_party/**/*.map
docs
cmd/?ool
`)
	if err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]bool{
		".git/config":                         true,
		"magnetico":                           true,
		"cmd/magnetico/main.go":               false,
		"internal/x/y_test.go":                true,
		"y_test.go":                           true,
		"internal/x/testdata/a.json":          true,
		"testdata/a.json":                     true,
		"internal/x/migrations/testdata/a.js": true,
		"internal/x/migrations/testdata/rc2_catalog_s.json": false,
		"migrations/testdata/rc2_catalog_s.json":            false,
		"third_party/a/b/c.map":                             true,
		"third_party/a/c.map":                               true,
		"third_party/a/c.js":                                false,
		"docs/a/b.md":                                       true,
		"internal/docs/b.md":                                false,
		"cmd/tool/main.go":                                  true,
		"cmd/tools/main.go":                                 false,
	} {
		if got := dockerignoreExcludes(rules, file); got != want {
			t.Errorf("%s: excluded = %v, want %v", file, got, want)
		}
	}
	for _, bad := range []string{"a/[ab]", `a\*`, "!"} {
		if _, err := parseDockerignore(bad); err == nil {
			t.Errorf("pattern %q: want an error", bad)
		}
	}
}

// goListPackage is the part of `go list -json` output the check reads.
type goListPackage struct {
	ImportPath string
	Dir        string
	GoFiles    []string
	SFiles     []string
	EmbedFiles []string
	Module     *struct{ Main bool }
	Error      *struct{ Err string }
}

// imageBuildInputs lists, relative to the module root, every file of the main
// module that the Dockerfile's go build compiles or embeds on the image
// platforms, plus go.mod, go.sum and the context paths the Dockerfile COPYs.
func imageBuildInputs(t *testing.T, root, dockerfile string) map[string]bool {
	t.Helper()
	if !strings.Contains(dockerfile, "-o /out/magnetico "+imageBuildTarget) {
		t.Fatalf("the Dockerfile no longer builds %s; update imageBuildTarget", imageBuildTarget)
	}
	inputs := map[string]bool{"go.mod": true, "go.sum": true}
	for _, platform := range imagePlatforms {
		goos, goarch, _ := strings.Cut(platform, "/")
		cmd := exec.Command("go", "list", "-deps", "-json", imageBuildTarget)
		cmd.Dir = root
		// GOFLAGS is replaced so a local -tags cannot change the file set;
		// -buildvcs=false keeps go list working in a checkout without .git
		// (as CI sets it).
		cmd.Env = append(os.Environ(), "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list for %s: %v\n%s", platform, err, stderr.String())
		}
		dec := json.NewDecoder(bytes.NewReader(out))
		for {
			var p goListPackage
			if err := dec.Decode(&p); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("decode go list output: %v", err)
			}
			if p.Error != nil {
				t.Fatalf("go list %s (%s): %s", p.ImportPath, platform, p.Error.Err)
			}
			if p.Module == nil || !p.Module.Main {
				continue
			}
			rel, err := filepath.Rel(root, p.Dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, files := range [][]string{p.GoFiles, p.SFiles, p.EmbedFiles} {
				for _, f := range files {
					inputs[path.Join(filepath.ToSlash(rel), f)] = true
				}
			}
		}
	}
	for _, src := range dockerfileContextCopies(t, dockerfile) {
		inputs[src] = true
	}
	return inputs
}

// dockerfileContextCopies returns the sources of the Dockerfile's COPY
// instructions that read the build context (not --from), except "." (the whole
// context, which the module file list above covers).
func dockerfileContextCopies(t *testing.T, dockerfile string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(dockerfile, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 || !strings.EqualFold(fields[0], "COPY") {
			continue
		}
		var args []string
		fromStage := false
		for _, f := range fields[1:] {
			switch {
			case strings.HasPrefix(f, "--from="):
				fromStage = true
			case strings.HasPrefix(f, "--"):
			default:
				args = append(args, f)
			}
		}
		if fromStage {
			continue
		}
		if len(args) < 2 || strings.HasPrefix(args[0], "[") || strings.HasSuffix(line, `\`) {
			t.Fatalf("COPY form not understood by this check: %q", line)
		}
		for _, src := range args[:len(args)-1] {
			if src != "." {
				out = append(out, path.Clean(src))
			}
		}
	}
	return out
}

// excludedBuildInputs returns the build inputs the given .dockerignore drops.
func excludedBuildInputs(t *testing.T, dockerignore string, inputs map[string]bool) []string {
	t.Helper()
	rules, err := parseDockerignore(dockerignore)
	if err != nil {
		t.Fatalf(".dockerignore: %v", err)
	}
	var out []string
	for f := range inputs {
		if dockerignoreExcludes(rules, f) {
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out
}

// TestDockerignoreKeepsImageBuildInputs fails when .dockerignore removes a
// source file, an embedded file (//go:embed), go.mod/go.sum or a file the
// Dockerfile COPYs from the context: the image build would fail on the next
// release tag.
func TestDockerignoreKeepsImageBuildInputs(t *testing.T) {
	root := testkit.ModuleRoot(t)
	dockerfile := readRepo(t, "Dockerfile")
	inputs := imageBuildInputs(t, root, dockerfile)

	embedded := 0
	for f := range inputs {
		if strings.Contains(f, "/testdata/rc2_catalog_") {
			embedded++
		}
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f))); err != nil {
			t.Errorf("image build input %s: %v", f, err)
		}
	}
	// Sanity: the inventory must see the embedded RC2 catalog snapshots, or it
	// is not looking at embedded files at all.
	if embedded != 5 {
		t.Fatalf("found %d embedded rc2_catalog_* snapshots among the build inputs, want 5: the inventory is broken or the snapshots changed", embedded)
	}

	for _, f := range excludedBuildInputs(t, readRepo(t, ".dockerignore"), inputs) {
		t.Errorf(".dockerignore excludes %s, which the image build reads; add an exception (!%s) or stop excluding it", f, f)
	}

	// The check catches the 0.8.0-rc3 failure: a final **/testdata rule (the
	// last matching rule wins) reports exactly the five catalog snapshots.
	regressed := readRepo(t, ".dockerignore") + "\n**/testdata\n"
	if got := excludedBuildInputs(t, regressed, inputs); len(got) != 5 {
		t.Errorf("without the rc2_catalog exception the check reports %d files, want the 5 snapshots: %v", len(got), got)
	}
}
