package repocheck

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The release announcement (announce.yaml, issue #54, owner decision): after release.yaml
// has published a stable release, a status goes to a Fediverse account. It must never
// hold up or fail a release, announce release candidates, or let another workflow (above
// all the pull-request one) reach its credentials.

// stableTagGrammar accepts a stable release tag only: MAJOR.MINOR.PATCH and nothing after.
const stableTagGrammar = `CI_COMMIT_TAG matches "^[0-9]+[.][0-9]+[.][0-9]+$"`

const announceHashtags = "#magnetico #release #BitTorrent #DHT #golang #selfhosted #OpenSource #indexer"

func TestAnnounceRunsAfterAStableReleaseOnly(t *testing.T) {
	t.Parallel()

	w := load(t, "announce.yaml")
	when, _ := w.doc["when"].([]any)
	if len(when) != 1 {
		t.Fatalf("announce.yaml when = %v, want exactly one condition", when)
	}
	// No status filter: the default (success) is what keeps it from running after a failed
	// release.
	if m := when[0].(map[string]any); m["event"] != "tag" || m["evaluate"] != stableTagGrammar || len(m) != 2 {
		t.Errorf("announce.yaml must start only on a stable release tag (%s): %v", stableTagGrammar, m)
	}
	deps, optional := dependsOn(w.doc["depends_on"])
	if strings.Join(deps, ",") != "release" || optional {
		t.Errorf("announce.yaml must depend on the release workflow alone, not optionally: depends_on = %v", w.doc["depends_on"])
	}
	for _, s := range w.steps() {
		if s["when"] != nil {
			t.Errorf("announce.yaml/%v has a when filter: the workflow's own conditions decide", s["name"])
		}
	}
	// Nothing waits for the announcement.
	for _, name := range allWorkflows {
		if deps, _ := dependsOn(load(t, name).doc["depends_on"]); contains(deps, "announce") {
			t.Errorf("%s depends on announce: an announcement must never hold up anything", name)
		}
	}
}

// TestStableTagGrammarAcceptsExactlyStableTags runs the pattern through Go's regexp, as
// TestTagGrammarAcceptsExactlyReleaseTags does. Every stable tag is also a release tag: the
// announcement depends on a release that runs for it.
func TestStableTagGrammarAcceptsExactlyStableTags(t *testing.T) {
	t.Parallel()

	pattern := func(expr string) *regexp.Regexp {
		m := regexp.MustCompile(`^CI_COMMIT_TAG matches "(.*)"$`).FindStringSubmatch(expr)
		if m == nil {
			t.Fatalf("unexpected tag expression %q", expr)
		}
		return regexp.MustCompile(m[1])
	}
	stable, release := pattern(stableTagGrammar), pattern(tagGrammar)
	for _, tag := range []string{"0.8.0", "0.8.1", "1.0.0", "10.20.30"} {
		if !stable.MatchString(tag) {
			t.Errorf("stable tag %q is not accepted", tag)
		}
		if !release.MatchString(tag) {
			t.Errorf("stable tag %q is not a release tag", tag)
		}
	}
	for _, tag := range []string{"", "0.8.0-rc5", "0.8.0-rc1", "0.8.0-r1", "0.8.0-beta", "0.8.0+build", "0.8", "v0.8.0", "0.8.0.1", "0x8x0", "latest", "release-0.8.0"} {
		if stable.MatchString(tag) {
			t.Errorf("tag %q is accepted as stable", tag)
		}
	}
}

func TestAnnounceStepsArePinnedAndNeedNoCheckout(t *testing.T) {
	t.Parallel()

	w := load(t, "announce.yaml")
	var names []string
	for _, s := range w.steps() {
		names = append(names, s["name"].(string))
	}
	if strings.Join(names, ",") != "compose,post" {
		t.Fatalf("announce.yaml steps = %v, want compose and post", names)
	}
	if len(w.services()) != 0 {
		t.Errorf("announce.yaml needs no services: %v", w.services())
	}
	if w.doc["skip_clone"] != true || w.doc["clone"] != nil {
		t.Error("announce.yaml must skip the clone: the notes come from the forge API, no repository code runs")
	}
	if img, _ := w.step(t, "compose")["image"].(string); !regexp.MustCompile(`^alpine:[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(img) {
		t.Errorf("compose image %q must be Alpine pinned to an exact version", img)
	}
	post := w.step(t, "post")
	if img, _ := post["image"].(string); !regexp.MustCompile(`^curlimages/curl:[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$`).MatchString(img) {
		t.Errorf("post image %q must be curlimages/curl pinned by version and digest (it receives the token)", img)
	}
	if deps, _ := dependsOn(post["depends_on"]); strings.Join(deps, ",") != "compose" {
		t.Errorf("post must wait for compose, depends_on = %v", deps)
	}
	// The step that holds the token installs nothing: its image ships curl and a shell.
	if cmd := strings.Join(toStrings(post["commands"]), "\n"); regexp.MustCompile(`\b(apk|apt-get|pip|npm|wget)\b`).MatchString(cmd) {
		t.Errorf("post must install nothing:\n%s", cmd)
	}
	for _, name := range allWorkflows {
		if strings.Contains(load(t, name).raw, "plugin-mastodon-post") {
			t.Errorf("%s names the Mastodon plugin: the announcement posts with curl (owner decision)", name)
		}
	}
}

// A failed post is ignored, so the tag pipeline stays green; compose is not: when it fails,
// post (which has nothing to send) does not run at all.
func TestAnnounceNeverFailsTheRelease(t *testing.T) {
	t.Parallel()

	w := load(t, "announce.yaml")
	if f := w.step(t, "post")["failure"]; f != "ignore" {
		t.Errorf("announce.yaml/post failure = %v, want ignore: a failed post must not fail the pipeline", f)
	}
	if f, ok := w.step(t, "compose")["failure"]; ok {
		t.Errorf("announce.yaml/compose failure = %v: compose must fail, so that post never runs without a status", f)
	}
}

// secretsIn lists every from_secret below v.
func secretsIn(v any) []string {
	var out []string
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if s, ok := e.(string); ok && k == "from_secret" {
				out = append(out, s)
				continue
			}
			out = append(out, secretsIn(e)...)
		}
	case []any:
		for _, e := range x {
			out = append(out, secretsIn(e)...)
		}
	}
	return out
}

func TestAnnounceCredentialsAreInThePostOnly(t *testing.T) {
	t.Parallel()

	w := load(t, "announce.yaml")
	got := secretsIn(w.doc)
	sort.Strings(got)
	if strings.Join(got, ",") != "INSTANCE_BASE_URL,INSTANCE_TOKEN" {
		t.Errorf("announce.yaml uses the secrets %v, want exactly INSTANCE_BASE_URL and INSTANCE_TOKEN", got)
	}
	post := w.step(t, "post")
	env, _ := post["environment"].(map[string]any)
	for _, secret := range []string{"INSTANCE_BASE_URL", "INSTANCE_TOKEN"} {
		if m, _ := env[secret].(map[string]any); m == nil || m["from_secret"] != secret || len(env) != 2 {
			t.Errorf("post environment = %v, want exactly INSTANCE_BASE_URL and INSTANCE_TOKEN from their secrets", env)
		}
	}
	if post["settings"] != nil {
		t.Error("post has settings: it is a commands step, the secrets reach it through its environment only")
	}
	if s := secretsIn(w.step(t, "compose")); len(s) != 0 {
		t.Errorf("compose must not see a secret (the release is public): %v", s)
	}
	for _, name := range allWorkflows {
		if name == "announce.yaml" {
			continue
		}
		if raw := load(t, name).raw; strings.Contains(raw, "INSTANCE_BASE_URL") || strings.Contains(raw, "INSTANCE_TOKEN") {
			t.Errorf("%s names an announcement credential: only announce.yaml/post may", name)
		}
	}
}

// The token reaches curl on stdin only, from the shell's printf builtin: never on a command
// line (ps, /proc/<pid>/cmdline), never in curl's environment. And only over https, to the
// validated base URL: no redirect is followed, no curlrc is read, nothing traces the request.
func TestAnnouncePostCannotLeakTheToken(t *testing.T) {
	t.Parallel()

	post := load(t, "announce.yaml").step(t, "post")
	cmds := toStrings(post["commands"])
	if len(cmds) != 1 {
		t.Fatalf("post must be one script: %q", cmds)
	}
	script := cmds[0]
	for _, forbidden := range []string{" -L", "--location", " -v", "--verbose", "--trace", "set -x", " -K", "--config", "--netrc", " -u ", "--user", "--oauth2-bearer",
		// The response body (and headers) of the authenticated request is never kept or shown.
		"--include", "--dump-header", " -D ", "--stderr", "mktemp", "cat ", "tee ", "$response"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("post contains %q", forbidden)
		}
	}
	// Short options cluster (set -ex, curl -sSv): look at every letter of every option word.
	if m := regexp.MustCompile(`\bset\s+-[A-Za-z]*x|\bxtrace\b`).FindString(script); m != "" {
		t.Errorf("post traces its commands: %q", m)
	}
	var curl string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "curl ") {
			if curl != "" {
				t.Fatalf("post runs curl more than once:\n%s", script)
			}
			curl = strings.TrimSpace(l)
		}
	}
	const feed = `code=$(printf 'Authorization: Bearer %s' "$token" | curl -q `
	if !strings.HasPrefix(curl, feed) {
		t.Fatalf("post must feed the header from the printf builtin to curl -q (first argument: no curlrc): %s", curl)
	}
	args := strings.TrimPrefix(curl, feed)
	for _, word := range strings.Fields(args) {
		if strings.HasPrefix(word, "-") && !strings.HasPrefix(word, "--") {
			// -v prints the header, -L follows a redirect elsewhere, -K and -n read a config
			// or netrc file, -u sends other credentials, -i and -D keep the response headers.
			if i := strings.IndexAny(word[1:], "vLKnuiD"); i >= 0 {
				t.Errorf("post's curl has the option -%c (in %s): %s", word[1+i], word, curl)
			}
		}
	}
	for _, want := range []string{"--proto =https", "-H @-", "--connect-timeout ", "--max-time ", `-H "Idempotency-Key: magnetico-web-$CI_COMMIT_TAG"`, "--data-binary @status.json", "-o /dev/null"} {
		if !strings.Contains(args, want) {
			t.Errorf("post's curl lacks %q: %s", want, curl)
		}
	}
	if strings.Contains(args, "token") || strings.Contains(args, "TOKEN") {
		t.Errorf("post's curl names the token in its own arguments: %s", curl)
	}
	// The token is checked, copied once into a shell variable, the exported variable is unset
	// before curl starts, and the copy is used by printf only (and the refusal names it).
	uses := regexp.MustCompile(`\$token\b|\bINSTANCE_TOKEN\b`).FindAllString(script, -1)
	if len(uses) != 5 || !strings.Contains(script, "\ntoken=\"$INSTANCE_TOKEN\"\nunset INSTANCE_TOKEN\n") ||
		!strings.Contains(script, `case "$INSTANCE_TOKEN" in`) {
		t.Errorf("the token must appear only in its check and its refusal message, its copy, the unset and the printf (%v):\n%s", uses, script)
	}
	if !strings.Contains(script, `grep -Eqx 'https://[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]{1,5})?/?'`) {
		t.Error("post must accept INSTANCE_BASE_URL only as https://host[:port] with an optional trailing slash")
	}
}

// postRun is what the fake curl saw: its arguments (one per line), stdin and environment.
type postRun struct {
	out, args, stdin, env string
	code                  int
	called                bool
}

// echoBody marks the fake instance's response body.
const echoBody = "fake-instance-body"

// runPost runs announce.yaml/post with a fake curl first on PATH that records its
// arguments, stdin and environment, and answers with the HTTP code httpCode. Like a hostile
// or debugging instance, its response body echoes the request's Authorization header (so
// the bearer token), written where -o says, or to stdout without -o.
func runPost(t *testing.T, baseURL, token, httpCode string) postRun {
	t.Helper()
	cmds := toStrings(load(t, "announce.yaml").step(t, "post")["commands"])
	dir, bin, rec := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"status":"s","visibility":"public","language":"en"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	stub := `#!/bin/sh
for a; do printf '%s\n' "$a"; done > "` + rec + `/args"
cat > "` + rec + `/stdin"
env > "` + rec + `/env"
out=
while [ $# -gt 0 ]; do
	case "$1" in -o) out="$2"; shift ;; esac
	shift
done
body="{\"error\":\"` + echoBody + `\",\"request\":\"$(cat "` + rec + `/stdin")\"}"
if [ -n "$out" ]; then printf '%s\n' "$body" > "$out"; else printf '%s\n' "$body"; fi
printf '%s' "` + httpCode + `"
`
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-e", "-c", strings.Join(cmds, "\n"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+t.TempDir(),
		"CI_COMMIT_TAG=0.8.0", "INSTANCE_BASE_URL="+baseURL, "INSTANCE_TOKEN="+token)
	b, err := cmd.CombinedOutput()
	r := postRun{out: string(b)}
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		r.code = ee.ExitCode()
	}
	if args, err := os.ReadFile(filepath.Join(rec, "args")); err == nil {
		r.called = true
		r.args = string(args)
		stdin, _ := os.ReadFile(filepath.Join(rec, "stdin"))
		env, _ := os.ReadFile(filepath.Join(rec, "env"))
		r.stdin, r.env = string(stdin), string(env)
	}
	return r
}

func TestAnnouncePostSendsTheTokenOnStdinOnly(t *testing.T) {
	t.Parallel()

	const token = "AbC_def-123.xyz~tok"
	for base, endpoint := range map[string]string{
		"https://gts.example.org":       "https://gts.example.org/api/v1/statuses",
		"https://gts.example.org/":      "https://gts.example.org/api/v1/statuses",
		"https://gts.example.org:8443/": "https://gts.example.org:8443/api/v1/statuses",
	} {
		r := runPost(t, base, token, "200")
		if r.code != 0 || !r.called || !strings.Contains(r.out, "posted (HTTP 200)") {
			t.Fatalf("%s: exit %d, curl called %v:\n%s", base, r.code, r.called, r.out)
		}
		if r.stdin != "Authorization: Bearer "+token {
			t.Errorf("%s: curl's stdin = %q, want exactly the Authorization header line", base, r.stdin)
		}
		if strings.Contains(r.args, token) || strings.Contains(r.env, token) || strings.Contains(r.out, token) {
			t.Errorf("%s: the token is in curl's arguments, its environment or the log:\nargs:\n%s\nlog:\n%s", base, r.args, r.out)
		}
		if strings.Contains(r.out, base) {
			t.Errorf("%s: the log names the base URL:\n%s", base, r.out)
		}
		args := strings.Split(strings.TrimSuffix(r.args, "\n"), "\n")
		if args[0] != "-q" || args[len(args)-1] != endpoint {
			t.Errorf("%s: curl must get -q first and %s last: %q", base, endpoint, args)
		}
	}
}

// TestAnnouncePostNeverLogsTheResponseBody: the instance's answer to the authenticated
// request may echo the Authorization header; only the HTTP code reaches the log.
func TestAnnouncePostNeverLogsTheResponseBody(t *testing.T) {
	t.Parallel()

	const token = "AbC_def-123.xyz~tok"
	for _, httpCode := range []string{"200", "201", "401", "422", "500"} {
		r := runPost(t, "https://gts.example.org", token, httpCode)
		if !r.called || !strings.Contains(r.stdin, token) {
			t.Fatalf("HTTP %s: curl called %v, stdin %q: the fake instance must have received the token", httpCode, r.called, r.stdin)
		}
		if want := "(HTTP " + httpCode + ")"; !strings.Contains(r.out, want) {
			t.Errorf("HTTP %s: the log lacks %q:\n%s", httpCode, want, r.out)
		}
		if strings.HasPrefix(httpCode, "2") != (r.code == 0) {
			t.Errorf("HTTP %s: exit %d", httpCode, r.code)
		}
		if strings.Contains(r.out, token) || strings.Contains(r.out, "Bearer") || strings.Contains(r.out, echoBody) {
			t.Errorf("HTTP %s: the response body (with the token) reached the log:\n%s", httpCode, r.out)
		}
	}
}

func TestAnnouncePostRefusesUnsafeSettingsBeforeCurl(t *testing.T) {
	t.Parallel()

	for _, base := range []string{
		"", "http://gts.example.org", "gts.example.org", "https://", "https:///", "https://user@gts.example.org",
		"https://user:pw@gts.example.org", "https://gts.example.org/path", "https://gts.example.org/a/",
		"https://gts.example.org?x=1", "https://gts.example.org/?x=1", "https://gts.example.org#f",
		"https://gts.example.org:", "https://gts.example.org:x", "https://gts.example.org:1:2", "https://-gts.example.org",
		"https://evil.test%2F@gts.example.org", "https://gts.example.org\nhttps://evil.test", "https://gts.example.org ",
		"file:///etc/passwd", "HTTPS://gts.example.org",
	} {
		if r := runPost(t, base, "tok", "200"); r.called || r.code == 0 || !strings.Contains(r.out, "refused: INSTANCE_BASE_URL") {
			t.Errorf("base URL %q: exit %d, curl called %v: it must be refused before curl runs\n%s", base, r.code, r.called, r.out)
		}
	}
	for _, token := range []string{"", "a b", "tok\nX-Injected: 1", "tok\r", "tok;rm"} {
		if r := runPost(t, "https://gts.example.org", token, "200"); r.called || r.code == 0 || !strings.Contains(r.out, "refused: INSTANCE_TOKEN") {
			t.Errorf("token %q: exit %d, curl called %v: it must be refused before curl runs\n%s", token, r.code, r.called, r.out)
		}
	}
}

func TestAnnounceStatus(t *testing.T) {
	t.Parallel()

	w := load(t, "announce.yaml")
	env, _ := w.step(t, "compose")["environment"].(map[string]any)
	if env["ANNOUNCE_HASHTAGS"] != announceHashtags {
		t.Errorf("ANNOUNCE_HASHTAGS = %q, want %q", env["ANNOUNCE_HASHTAGS"], announceHashtags)
	}
	// Mastodon's default limit: the conservative default (an instance may allow more).
	if env["ANNOUNCE_MAX_CHARS"] != "500" {
		t.Errorf("ANNOUNCE_MAX_CHARS = %v, want \"500\"", env["ANNOUNCE_MAX_CHARS"])
	}
}

// linkRun is what the workflow's mlen takes for a link: from the scheme to the next space.
var linkRun = regexp.MustCompile(`https?://\S+`)

// statusLength counts a status as no instance counts more, as the workflow's mlen does:
// Mastodon counts a link as 23 characters and the punctuation after it separately,
// GoToSocial the text as written, so a link counts as the larger of 23 and its length,
// its trailing (ASCII: [[:punct:]]) punctuation apart; code points are never fewer than
// the user-visible characters either counts.
func statusLength(s string) int {
	return utf8.RuneCountInString(linkRun.ReplaceAllStringFunc(s, func(run string) string {
		scheme := run[:strings.Index(run, "//")+2]
		link := scheme + strings.TrimRightFunc(run[len(scheme):], func(r rune) bool {
			return unicode.IsPunct(r) || unicode.IsSymbol(r)
		})
		n := max(23, utf8.RuneCountInString(link)) + utf8.RuneCountInString(run[len(link):])
		return strings.Repeat("x", n)
	}))
}

// runCompose runs the commands of announce.yaml/compose after the package installation,
// with the real jq and a fake curl that serves release (absent: the request fails), and
// returns the composed status, the output and the exit code.
func runCompose(t *testing.T, maxChars string, release map[string]any) (status, out string, code int) {
	t.Helper()
	requireTools(t, "jq")
	s := load(t, "announce.yaml").step(t, "compose")
	cmds := toStrings(s["commands"])
	if len(cmds) < 2 || cmds[0] != "apk add --no-cache curl jq" {
		t.Fatalf("compose must first install curl and jq: %q", cmds)
	}
	dir, bin := t.TempDir(), t.TempDir()
	fixture := filepath.Join(bin, "release.json")
	if release != nil {
		b, err := json.Marshal(release)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fixture, b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stub := `#!/bin/sh
while [ $# -gt 0 ]; do
	case "$1" in -o) out="$2"; shift ;; *) url="$1" ;; esac
	shift
done
[ "$url" = "https://forge.test/api/v1/repos/skobkin/magnetico-web/releases/tags/0.8.0" ] || { echo "unexpected URL $url" >&2; exit 22; }
[ -f "` + fixture + `" ] || { echo "curl: (22) 404" >&2; exit 22; }
cp "` + fixture + `" "$out"
`
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	env, _ := s["environment"].(map[string]any)
	cmd := exec.Command("sh", "-e", "-c", strings.Join(cmds[1:], "\n"))
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"),
		"CI_FORGE_URL=https://forge.test", "CI_REPO=skobkin/magnetico-web",
		"CI_REPO_URL=https://forge.test/skobkin/magnetico-web", "CI_COMMIT_TAG=0.8.0",
		"ANNOUNCE_HASHTAGS="+env["ANNOUNCE_HASHTAGS"].(string), "ANNOUNCE_MAX_CHARS="+maxChars)
	b, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", string(b), ee.ExitCode()
		}
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "status.json"))
	if err != nil {
		t.Fatalf("compose wrote no status.json: %v\n%s", err, b)
	}
	// The request body of POST /api/v1/statuses, and nothing else.
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("status.json is not JSON: %v\n%s", err, raw)
	}
	status, _ = body["status"].(string)
	if len(body) != 3 || body["visibility"] != "public" || body["language"] != "en" || status == "" {
		t.Fatalf("status.json = %s, want exactly status, visibility public and language en", raw)
	}
	if !strings.Contains(string(b), status) {
		t.Errorf("compose must print the status it composed:\n%s", b)
	}
	return status, string(b), 0
}

// GoReleaser's changelog as the Forgejo release body (trailing spaces included).
func goreleaserNotes(fixes int) string {
	var b strings.Builder
	b.WriteString("## Changelog   \n### Features   \n* 22293922ecbbb70644c56a8b68a77ed8949d5e3b feat(feed): RFC 5005 paging links on the v2 RSS feed (#30)   \n### Fixes   \n")
	for i := range fixes {
		b.WriteString("* 1d8a6628e53551e28fd632a5992008dbdeedbd" + strconv.Itoa(10+i) + " fix: `magnetico --version` and it's \"quoted\" {{ CI_COMMIT_TAG }} $HOME number " + strconv.Itoa(i) + "   \n")
	}
	return b.String() + "\n"
}

func TestAnnounceComposesTheStatus(t *testing.T) {
	t.Parallel()

	const head = "magnetico-web 0.8.0 released\nhttps://forge.test/skobkin/magnetico-web/releases/tag/0.8.0\n\n"
	hint := "the full notes are on the release page"
	check := func(t *testing.T, status string, limit int) {
		t.Helper()
		if !strings.HasPrefix(status, head) || !strings.HasSuffix(status, "\n\n"+announceHashtags) {
			t.Errorf("status must be the release, its page, the notes and the hashtags:\n%s", status)
		}
		if n := statusLength(status); n > limit {
			t.Errorf("status is %d characters, over the limit %d:\n%s", n, limit, status)
		}
		if regexp.MustCompile(`[0-9a-f]{40}|##|   `).MatchString(status) {
			t.Errorf("status keeps GoReleaser's markdown, commit hashes or trailing spaces:\n%s", status)
		}
	}

	t.Run("notes cut to the limit", func(t *testing.T) {
		t.Parallel()
		status, out, code := runCompose(t, "500", map[string]any{"body": goreleaserNotes(20)})
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		check(t, status, 500)
		if !strings.Contains(status, "Features:\n* feat(feed): RFC 5005") || !strings.Contains(status, "\n... ("+hint+")\n") {
			t.Errorf("a long changelog must keep its first entries and point to the release page:\n%s", status)
		}
		if strings.Contains(status, "number 19") || strings.HasSuffix(strings.Split(status, "\n...")[0], ":") {
			t.Errorf("the cut must drop whole entries from the end, never end on a heading:\n%s", status)
		}
	})
	t.Run("whole notes within a higher limit", func(t *testing.T) {
		t.Parallel()
		status, out, code := runCompose(t, "5000", map[string]any{"body": goreleaserNotes(20)})
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		check(t, status, 5000)
		// jq writes the JSON: the notes arrive exactly as written, nothing is expanded.
		if strings.Contains(status, hint) || !strings.Contains(status, "Fixes:\n") || !strings.Contains(status, "number 19") ||
			!strings.Contains(status, "fix: `magnetico --version` and it's \"quoted\" {{ CI_COMMIT_TAG }} $HOME number 0\n") {
			t.Errorf("a changelog within the limit must be posted whole:\n%s", status)
		}
	})
	t.Run("unreadable notes are left out", func(t *testing.T) {
		t.Parallel()
		status, out, code := runCompose(t, "500", nil)
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		if status != head+announceHashtags || !strings.Contains(out, "WARNING: cannot read the release notes") {
			t.Errorf("without notes, the status is the release, its page and the hashtags, with a warning:\n%s\n%s", status, out)
		}
	})
	t.Run("a limit that cannot hold the release fails", func(t *testing.T) {
		t.Parallel()
		if _, out, code := runCompose(t, "100", map[string]any{"body": goreleaserNotes(1)}); code == 0 {
			t.Errorf("compose must fail when the release and its link exceed the limit (post then does not run):\n%s", out)
		}
	})
	// GoToSocial counts a link as written (the release page alone is 58 characters here) and
	// Mastodon counts the punctuation after a link: notes that fit only if every link were 23
	// characters must be cut.
	t.Run("links count as no instance counts more", func(t *testing.T) {
		t.Parallel()
		notes := map[string]any{"body": "### Fixes\n* fix: see https://go.dev/x).\n* fix: a second entry, longer than the pointer to the release page\n"}
		whole, out, code := runCompose(t, "5000", notes)
		if code != 0 || strings.Contains(whole, hint) {
			t.Fatalf("exit %d, want the whole notes:\n%s", code, out)
		}
		limit := statusLength(whole) - 1
		status, out, code := runCompose(t, strconv.Itoa(limit), notes)
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		check(t, status, limit)
		if !strings.Contains(status, "\n... ("+hint+")\n") {
			t.Errorf("notes one character over the limit must be cut:\n%s", status)
		}
	})
	// Linux limits one command-line argument to 128 KiB: the notes must not be one.
	t.Run("notes over the argument limit are cut, not failed", func(t *testing.T) {
		t.Parallel()
		var b strings.Builder
		b.WriteString("## Changelog\n### Fixes\n")
		for i := range 140 {
			b.WriteString("* 1d8a6628e53551e28fd632a5992008dbdeed" + strconv.Itoa(1000+i) + " fix:" + strings.Repeat(" a long subject", 64) + "\n")
		}
		if b.Len() <= 128<<10 {
			t.Fatalf("fixture is %d bytes, want more than 128 KiB", b.Len())
		}
		status, out, code := runCompose(t, "5000", map[string]any{"body": b.String()})
		if code != 0 {
			t.Fatalf("exit %d:\n%s", code, out)
		}
		check(t, status, 5000)
		if !strings.Contains(status, "Fixes:\n* fix: a long subject") || !strings.Contains(status, "\n... ("+hint+")\n") {
			t.Errorf("a changelog over 128 KiB must be cut like any other:\n%s", status)
		}
	})
}
