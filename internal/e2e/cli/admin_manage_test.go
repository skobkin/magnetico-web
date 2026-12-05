package cli

// The management actions of the administrator section (#94) against the real
// binaries: `web` runs as the restricted runtime role of web-deployment.md §4,
// `ingest` as the owner account, and everything the browser changes is checked
// where it takes effect. The tracker check stays off (webEnv), so no tracker is
// ever contacted.

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
)

// manageWorld is a database with every schema, an administrator and a plain
// account, a running ingest, and a restricted web role without any grant yet.
type manageWorld struct {
	t              *testing.T
	bin, dsn       string
	role, operator string
	roleDSN        string
	ingestAddr     string
	ingest         *harnessProc
	web            *runningWeb
	admin          *webBrowser
}

func newManageWorld(t *testing.T) *manageWorld {
	t.Helper()
	bin := buildBinary(t)
	cl := pgtest.IntegrationCluster(t)
	suffix := pgtest.RandomSuffix()
	role, operator := "wrt_"+suffix, "wop_"+suffix
	adminExec := func(q string) error {
		c, err := pgx.Connect(context.Background(), cl.AdminDSN)
		if err != nil {
			return err
		}
		defer c.Close(context.Background())
		_, err = c.Exec(context.Background(), q)
		return err
	}
	for _, r := range []string{role, operator} {
		if err := adminExec("CREATE ROLE " + pgtest.QuoteIdent(r) + " LOGIN"); err != nil {
			t.Fatal(err)
		}
		// Registered before the database is created, so it runs after it is dropped.
		t.Cleanup(func() { _ = adminExec("DROP ROLE IF EXISTS " + pgtest.QuoteIdent(r)) })
	}
	w := &manageWorld{t: t, bin: bin, dsn: harnessAppAccount(t), role: role, operator: operator}
	u, err := url.Parse(w.dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "rt-secret-pw")
	w.roleDSN = u.String()
	for _, cmd := range []string{"schema-init", "web-schema-init", "ingest-schema-init", "stats-schema-init"} {
		if out, code := runWebSchemaInit(t, w.bin, w.dsn, cmd); code != 0 {
			t.Fatalf("migrate %s: exit %d: %s", cmd, code, out)
		}
	}
	return w
}

// grant runs one documented grant block, as the owner, for the world's roles.
func (w *manageWorld) grant(block string) {
	w.t.Helper()
	sqlExec(w.t, w.dsn, strings.NewReplacer("magnetico_web_rt", pgtest.QuoteIdent(w.role),
		"magnetico_web_op", pgtest.QuoteIdent(w.operator)).Replace(docsGrantBlock(w.t, block)))
}

func (w *manageWorld) start() {
	w.t.Helper()
	w.ingestAddr = freeLoopbackAddr(w.t)
	w.ingest = harnessStart(w.t, w.bin, []string{"MAGNETICO_INGEST_DATABASE=" + w.dsn, "MAGNETICO_INGEST_LISTEN=" + w.ingestAddr}, "ingest")
	waitFor(w.t, "ingest", func() bool { return existsStatus(w.ingestAddr, "not-a-token") == http.StatusUnauthorized })
	w.web = startWeb(w.t, w.bin, w.roleDSN, "http")
	mkAccount(w.t, w.bin, w.dsn, "boss", "admin")
	mkAccount(w.t, w.bin, w.dsn, "carol", "")
	w.admin = newBrowser(w.t, w.web.addr)
	if resp := w.admin.login("boss", adminPW); resp.StatusCode != 303 {
		w.t.Fatalf("login boss: %d\n%s", resp.StatusCode, w.admin.body)
	}
}

// change posts one administrator form with the session's CSRF token and
// requires the status.
func (w *manageWorld) change(want int, path string, form url.Values) *http.Response {
	w.t.Helper()
	w.admin.get("/admin")
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", w.admin.token())
	resp := w.admin.post(path, form)
	if resp.StatusCode != want {
		w.t.Fatalf("POST %s: %d, want %d\n%s", path, resp.StatusCode, want, w.admin.body)
	}
	return resp
}

var (
	crawlerTokenShown = regexp.MustCompile(`<code>(mgc_[A-Za-z0-9_-]+)</code>`)
	passwordLinkShown = regexp.MustCompile(`<code>http://[^/<]+(/password/(?:reset|setup)/[A-Za-z0-9_-]+)</code>`)
)

func (w *manageWorld) shown(re *regexp.Regexp) string {
	w.t.Helper()
	m := re.FindStringSubmatch(w.admin.body)
	if m == nil {
		w.t.Fatalf("nothing shown matches %s:\n%s", re, w.admin.body)
	}
	return m[1]
}

// The documented grants are what the management actions need, and no more: the
// service starts without the optional ones, refuses the changes they cover, and
// performs every change once they are there.
func TestAdministratorManagementWithTheDocumentedRoleBinary(t *testing.T) {
	t.Parallel()
	w := newManageWorld(t)
	w.grant("grants")
	w.grant("stats-grants")
	w.start()
	var secrets []string

	// ---- without the optional grants ------------------------------------------
	const trackerURL = "udp://tracker.test.invalid:6969/announce"
	trackers := sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_web.trackers`)
	w.change(409, "/admin/trackers", url.Values{"url": {trackerURL}})
	w.change(409, "/admin/crawlers", url.Values{"name": {"web-a"}})
	if got := sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_web.trackers`); got != trackers {
		t.Fatalf("a tracker was added without the grant: %d -> %d", trackers, got)
	}
	if n := sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_ingest.crawlers`); n != 0 {
		t.Fatalf("a crawler was added without the grant: %d", n)
	}

	// The grants take effect without a restart. They let the role write a token
	// digest, never read one.
	w.grant("manage-grants")
	role, err := pgx.Connect(context.Background(), w.roleDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer role.Close(context.Background())
	if _, err := role.Exec(context.Background(), `SELECT token_hash FROM magnetico_ingest.crawlers`); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("the web role reading token_hash: %v", err)
	}

	// ---- crawlers -------------------------------------------------------------
	add := func(name string) (id, token string) {
		w.change(200, "/admin/crawlers", url.Values{"name": {name}})
		token = w.shown(crawlerTokenShown)
		return sqlString(t, w.dsn, `SELECT crawler_id::text FROM magnetico_ingest.crawlers WHERE name = $1`, name), token
	}
	idA, oldA := add("web-a")
	idB, tokB := add("web-b")
	for name, tok := range map[string]string{"web-a": oldA, "web-b": tokB} {
		if st := existsStatus(w.ingestAddr, tok); st != 200 {
			t.Fatalf("ingest refuses the token of %s made on the web: %d", name, st)
		}
	}
	w.change(200, "/admin/crawlers/"+idA+"/rotate-token", nil)
	newA := w.shown(crawlerTokenShown)
	w.change(303, "/admin/crawlers/"+idB+"/disable", nil)
	begin := time.Now()
	if st := existsStatus(w.ingestAddr, newA); newA == oldA || st != 200 {
		t.Fatalf("the rotated token: same=%v, %d", newA == oldA, st)
	}
	secrets = append(secrets, oldA, newA, tokB)

	// ---- accounts (while the crawler changes propagate) -----------------------
	carol := sqlString(t, w.dsn, `SELECT id::text FROM magnetico_web.users WHERE username = 'carol'`)
	userURL := "/admin/users/" + carol
	signIn := func(pw string) (*webBrowser, int) {
		b := newBrowser(t, w.web.addr)
		return b, b.login("carol", pw).StatusCode
	}
	cb, st := signIn(adminPW)
	if st != 303 {
		t.Fatalf("carol cannot sign in: %d", st)
	}
	apiToken, rssToken := cb.mint("api"), cb.mint("rss")
	secrets = append(secrets, apiToken, rssToken)
	apiStatus := func() int {
		req, _ := newRequest("GET", "http://"+w.web.addr+"/api/v2/torrents", "")
		req.Header.Set("Authorization", "Bearer "+apiToken)
		return newBrowser(t, w.web.addr).do(req).StatusCode
	}
	if got := apiStatus(); got != 200 {
		t.Fatalf("carol's API token: %d", got)
	}
	revoked := func(table string) int {
		return sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_web.`+table+` WHERE revoked_at IS NOT NULL`)
	}
	w.change(303, userURL+"/revoke-api-tokens", nil)
	if got := apiStatus(); got != 401 || revoked("rss_tokens") != 0 {
		t.Fatalf("after revoking the API tokens: API %d, RSS tokens revoked %d", got, revoked("rss_tokens"))
	}
	w.change(303, userURL+"/revoke-rss-tokens", nil)
	if revoked("rss_tokens") != 1 {
		t.Fatal("the RSS token was not revoked")
	}

	w.change(303, userURL+"/add-invites", url.Values{"count": {"3"}})
	codes := sqlStrings(t, w.dsn, `SELECT code FROM magnetico_web.invites WHERE owner_id = $1::bigint ORDER BY id`, carol)
	if len(codes) != 3 {
		t.Fatalf("%d invitations", len(codes))
	}
	secrets = append(secrets, codes...)
	cb.get("/account?tab=invitations")
	for _, c := range codes {
		if !strings.Contains(cb.body, c) {
			t.Error("the owner does not see an invitation added by the administrator")
		}
	}
	for _, p := range []string{userURL, "/admin/invitations"} {
		w.admin.get(p)
		for _, c := range codes {
			if strings.Contains(w.admin.body, c) {
				t.Errorf("%s shows an invitation code", p)
			}
		}
	}
	first := sqlCount(t, w.dsn, `SELECT min(id) FROM magnetico_web.invites WHERE owner_id = $1::bigint`, carol)
	w.change(303, "/admin/invitations/"+strconv.Itoa(first)+"/revoke", nil)
	if got := revoked("invites"); got != 1 {
		t.Fatalf("revoking one invitation revoked %d", got)
	}
	w.change(303, userURL+"/revoke-invites", nil)
	if got := revoked("invites"); got != 3 {
		t.Fatalf("revoking the unused invitations left %d of 3 revoked", got)
	}

	w.change(303, userURL+"/disable", nil)
	if _, st := signIn(adminPW); st == 303 {
		t.Fatal("a disabled account can sign in")
	}
	w.change(303, userURL+"/enable", nil)
	if _, st := signIn(adminPW); st != 303 {
		t.Fatalf("an enabled account cannot sign in: %d", st)
	}

	// The reset link works.
	w.change(200, userURL+"/password-link", nil)
	link := w.shown(passwordLinkShown)
	secrets = append(secrets, link)
	const newPW = "a-password-set-through-the-link"
	holder := newBrowser(t, w.web.addr)
	holder.get(link)
	if resp := holder.post(link, url.Values{"password": {newPW}, "password2": {newPW}, "csrf_token": {holder.token()}}); resp.StatusCode != 303 {
		t.Fatalf("using the reset link: %d\n%s", resp.StatusCode, holder.body)
	}
	if _, st := signIn(newPW); st != 303 {
		t.Fatalf("sign-in with the password set through the link: %d", st)
	}

	// ---- trackers -------------------------------------------------------------
	w.change(303, "/admin/trackers", url.Values{"url": {trackerURL}})
	tid := sqlString(t, w.dsn, `SELECT id::text FROM magnetico_web.trackers WHERE url = $1`, trackerURL)
	const edited = "udp://other.test.invalid:6969/announce"
	w.change(303, "/admin/trackers/"+tid+"/edit", url.Values{"url": {edited}, "position": {"1"}})
	if got := sqlString(t, w.dsn, `SELECT url FROM magnetico_web.trackers WHERE id = $1::bigint`, tid); got != edited {
		t.Fatalf("the edited tracker: %q", got)
	}
	// The check is off, so asking for one is refused and nothing is probed.
	w.change(409, "/admin/trackers/"+tid+"/check", nil)
	w.change(409, "/admin/trackers/check", nil)
	w.change(303, "/admin/trackers/"+tid+"/remove", nil)
	if got := sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_web.trackers`); got != trackers {
		t.Fatalf("%d trackers after add and remove, want %d", got, trackers)
	}
	if n := sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_web.tracker_status`); n != 0 {
		t.Fatalf("%d tracker check results although the check is off", n)
	}

	// ---- crawlers: the running ingest applies rotate and disable --------------
	waitFor(t, "ingest to refuse the old and the disabled token", func() bool {
		return existsStatus(w.ingestAddr, oldA) == 401 && existsStatus(w.ingestAddr, tokB) == 401
	})
	if d := time.Since(begin); d > 75*time.Second {
		t.Errorf("rotate and disable took %v to reach ingest (bound: 60 s)", d)
	}
	if st := existsStatus(w.ingestAddr, newA); st != 200 {
		t.Errorf("the rotated crawler: %d", st)
	}
	w.change(303, "/admin/crawlers/"+idB+"/enable", nil)
	if n := sqlCount(t, w.dsn, `SELECT count(*) FROM magnetico_ingest.crawlers WHERE name = 'web-b' AND enabled AND disabled_at IS NULL`); n != 1 {
		t.Error("the crawler was not enabled")
	}

	// ---- what was logged ------------------------------------------------------
	logs := w.web.out.String()
	if n := strings.Count(logs, "admin action"); n < 15 {
		t.Errorf("%d admin action log lines", n)
	}
	for _, s := range secrets {
		if strings.Contains(logs, strings.TrimPrefix(s, "/password/reset/")) {
			t.Errorf("a secret (%.8s…) reached the web log", s)
		}
	}
}
