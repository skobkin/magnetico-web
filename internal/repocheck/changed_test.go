package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/testkit"
)

// changed runs ci/changed.sh RULE for an event and a list of changed files (nil: no list).
func changed(t *testing.T, rule, event string, files []string) string {
	t.Helper()
	list := filepath.Join(t.TempDir(), "changed")
	if files != nil {
		if err := os.WriteFile(list, []byte(strings.Join(files, "\n")), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("sh", filepath.Join(testkit.ModuleRoot(t), "ci", "changed.sh"), rule)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "CI_PIPELINE_EVENT=" + event, "CI_CHANGED_FILES=" + list}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("changed.sh %s: %v\n%s", rule, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestChangedSkipsOnlyWhatAPullRequestCannotAffect(t *testing.T) {
	for _, c := range []struct {
		rule  string
		files []string
		want  string
	}{
		{"go", []string{"docs/specs/web-v1.md", "docs/wip/x/report.md"}, "skip"},
		{"go", []string{"docs/a.md", "README.md"}, "run"},
		{"go", []string{"internal/web/ui/static/admin.js"}, "run"},
		{"govulncheck", []string{"docs/a.md", "internal/web/ui/static/admin.js"}, "skip"},
		{"govulncheck", []string{"internal/web/admin/telemetry.go"}, "run"},
		{"govulncheck", []string{"go.sum"}, "run"},
		{"native", []string{"docs/a.md", "internal/web/admin/telemetry_test.go", "internal/e2e/cli/web_test.go", "internal/web/ui/jstest/admin_test.js", "internal/repocheck/x_test.go"}, "skip"},
		{"native", []string{"internal/web/ui/static/admin.js"}, "run"},                  // embedded in the binary
		{"native", []string{"persistence/migrations/testdata/rc2_catalog.json"}, "run"}, // testdata can be embedded
		{"native", []string{"README.md"}, "run"},                                        // shipped in the archives
		{"native", []string{"ci/native-smoke.sh"}, "run"},                               // the smoke test itself
		{"go", []string{"docs/a.md", ".woodpecker/ci.yaml"}, "run"},                     // the workflow: always run
		{"govulncheck", []string{"ci/changed.sh"}, "run"},                               // the skip tool itself
		{"native", []string{"docs/a.md", "ci/test-readers.txt"}, "run"},                 // the skip tool's data
		{"unknown-rule", []string{"docs/a.md"}, "run"},                                  // fail-safe
		{"go", []string{"", "docs/a.md", ""}, "skip"},                                   // blank lines
	} {
		if got := changed(t, c.rule, "pull_request", c.files); got != c.want {
			t.Errorf("%s %v = %s, want %s", c.rule, c.files, got, c.want)
		}
	}
}

func TestChangedNeverSkipsOutsidePullRequestsOrWithoutAList(t *testing.T) {
	docs := []string{"docs/a.md"}
	for _, ev := range []string{"push", "tag", "manual", "cron", ""} {
		if got := changed(t, "go", ev, docs); got != "run" {
			t.Errorf("event %q: %s, want run (only a pull request may skip)", ev, got)
		}
	}
	if got := changed(t, "go", "pull_request", nil); got != "run" {
		t.Errorf("no list: %s, want run", got)
	}
	if got := changed(t, "go", "pull_request", []string{}); got != "run" {
		t.Errorf("empty list: %s, want run", got)
	}
}

// The skips of ci.yaml: each guarded step asks ci/changed.sh first, with its rule (the
// native snapshot and its smoke test with the same one, or the smoke test would look for
// archives that were not built), and merge-target writes the list the script reads.
func TestCIStepsAskChangedFirst(t *testing.T) {
	w := load(t, "ci.yaml")
	guard := regexp.MustCompile(`^if \[ "\$\(sh ci/changed\.sh ([a-z]+)\)" = skip \]; then echo "skipped: [^"\n]+"; exit 0; fi\n?$`)
	for step, rule := range map[string]string{
		"fmt": "go", "lint": "go", "vet": "go", "build": "go",
		"govulncheck": "govulncheck", "native-snapshot": "native", "native-smoke": "native",
	} {
		cmds := toStrings(w.step(t, step)["commands"])
		if len(cmds) == 0 {
			t.Errorf("ci.yaml/%s has no commands", step)
			continue
		}
		if m := guard.FindStringSubmatch(cmds[0]); m == nil || m[1] != rule {
			t.Errorf("ci.yaml/%s must begin with the ci/changed.sh %s guard: %q", step, rule, cmds[0])
		}
	}
	mt := strings.Join(toStrings(w.step(t, "merge-target")["commands"]), "\n")
	if !strings.Contains(mt, "git diff --no-renames --name-only FETCH_HEAD HEAD > .git/ci-changed-files") {
		t.Error("ci.yaml/merge-target must write the pull request's changed files to .git/ci-changed-files")
	}
}
