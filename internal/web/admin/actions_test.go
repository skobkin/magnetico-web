package admin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/internal/web/webschema"
	"github.com/skobkin/magnetico-web/persistence"
)

// The changes are tested against a real database through the router; the CSRF
// and role checks of AdminForm are tested with the real guard in the auth
// package.

type actionEnv struct {
	t       *testing.T
	ctx     context.Context
	dsn     string
	pool    *pgxpool.Pool
	store   *accounts.Store
	srv     *server.Server
	rootID  int64
	actions Actions
}

func newActionEnv(t *testing.T, tune ...func(*actionEnv)) *actionEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	if err := persistence.InitSchema(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	if _, err := webschema.Init(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e := &actionEnv{t: t, ctx: ctx, dsn: dsn, pool: pool, store: accounts.New(pool)}
	e.rootID = e.user("root")
	public, _ := url.Parse("https://magnet.example.org")
	e.actions = Actions{PublicBase: public,
		Manager: manage.New(manage.Config{Accounts: e.store, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})}
	for _, f := range tune {
		f(e)
	}
	e.srv = newServer(t)
	guard := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(access.IntoContext(r.Context(), access.Grant(e.rootID, "root"))))
		})
	}
	for _, a := range []server.Access{server.Admin, server.AdminJSON, server.AdminForm} {
		e.srv.Router().SetGuard(a, guard)
	}
	Install(e.srv, stats.NewService(pool), data.New(pool), TrackerCheck{}, nil, e.actions)
	return e
}

func (e *actionEnv) user(name string) int64 {
	e.t.Helper()
	r, err := e.store.CreateUser(e.ctx, accounts.CreateUserParams{Username: name})
	if err != nil {
		e.t.Fatal(err)
	}
	return r.ID
}

func (e *actionEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *actionEnv) count(sql string, args ...any) (n int) {
	e.t.Helper()
	if err := e.pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (e *actionEnv) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	e.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, "https://magnet.example.org"+path, body)
	req.RemoteAddr = "203.0.113.9:1"
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (e *actionEnv) get(path string) string {
	e.t.Helper()
	rec := e.do("GET", path, nil)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-store" {
		e.t.Errorf("GET %s: Cache-Control %q", path, cc)
	}
	return rec.Body.String()
}

// change posts a change that must redirect to want, and returns the page there.
func (e *actionEnv) change(path string, form url.Values, want string) string {
	e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	rec := e.do("POST", path, form)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != want {
		e.t.Fatalf("POST %s: %d %q, want 303 %q\n%s", path, rec.Code, rec.Header().Get("Location"), want, rec.Body)
	}
	return e.get(want)
}

func (e *actionEnv) refused(path string, form url.Values, status int, text string) {
	e.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	rec := e.do("POST", path, form)
	if rec.Code != status || !strings.Contains(rec.Body.String(), text) {
		e.t.Errorf("POST %s: %d, want %d with %q\n%s", path, rec.Code, status, text, rec.Body)
	}
}

func contains(t *testing.T, page string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(page, w) {
			t.Errorf("the page lacks %q", w)
		}
	}
}

func lacks(t *testing.T, page string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(page, w) {
			t.Errorf("the page shows %q", w)
		}
	}
}

func num(n int64) string { return strconv.FormatInt(n, 10) }

func TestUserPageShowsTheAccountWithoutCredentials(t *testing.T) {
	e := newActionEnv(t)
	eve := e.user("eve")
	code := strings.Repeat("C", 22)
	e.exec(`UPDATE magnetico_web.users SET password_hash = '$argon2id$v=19$m=65536,t=3,p=4$SECRETSALT$SECRETHASH' WHERE id = $1`, eve)
	e.exec(`INSERT INTO magnetico_web.invites (owner_id, code) VALUES ($1, $2)`, eve, code)
	e.exec(`INSERT INTO magnetico_web.api_tokens (token_hash, user_id, label) VALUES (decode(repeat('ab', 32), 'hex'), $1, 'my-cli')`, eve)

	path := "/admin/users/" + num(eve)
	page := e.get(path)
	contains(t, page, "<h1>eve</h1>", "my-cli", "Revoke all API tokens", "Disable account", "Reset password", "Add invitations",
		"Revoke unused invitations (1)", `action="`+path+`/disable"`, `data-confirm="disable"`, `<dialog class="confirm-dialog" id="disable"`,
		`type="number" name="count" min="1" max="1000"`, "Invite graph", `<script src="/static/admin.`)
	lacks(t, page, code, "SECRETHASH", strings.Repeat("ab", 8), "Revoke all RSS tokens", "Enable account")

	// The account's own page offers no way to lock itself out.
	own := e.get("/admin/users/" + num(e.rootID))
	contains(t, own, "this is your account")
	lacks(t, own, "Disable account")

	// The listing leads here.
	contains(t, e.get("/admin/users"), `<a href="`+path+`">eve</a>`)
	contains(t, e.get("/admin/invitations"), `<a href="`+path+`">eve</a>`, `action="/admin/invitations/`)

	for path, want := range map[string]int{"/admin/users/999999": 404, "/admin/users/01": 400, "/admin/users/x": 400, "/admin/users/-1": 400} {
		if rec := e.do("GET", path, nil); rec.Code != want {
			t.Errorf("GET %s: %d, want %d", path, rec.Code, want)
		}
	}
}

func TestAConfirmationPageChangesNothing(t *testing.T) {
	e := newActionEnv(t)
	eve := e.user("eve")
	path := "/admin/users/" + num(eve)
	for _, action := range []string{"disable", "password-link", "revoke-api-tokens", "revoke-rss-tokens", "add-invites", "revoke-invites"} {
		contains(t, e.get(path+"/"+action), `<form method="post" action="`+path+"/"+action+`"`, `href="`+path+`"`, "eve")
	}
	if e.count(`SELECT count(*) FROM magnetico_web.users WHERE active`) != 2 || e.count(`SELECT count(*) FROM magnetico_web.invites`) != 0 {
		t.Fatal("a GET changed something")
	}
}

func TestAccountChanges(t *testing.T) {
	e := newActionEnv(t)
	eve := e.user("eve")
	path := "/admin/users/" + num(eve)
	e.exec(`INSERT INTO magnetico_web.api_tokens (token_hash, user_id) VALUES (decode(repeat('01', 32), 'hex'), $1)`, eve)
	e.exec(`INSERT INTO magnetico_web.rss_tokens (token_hash, user_id) VALUES (decode(repeat('02', 32), 'hex'), $1)`, eve)

	contains(t, e.change(path+"/disable", nil, path+"?done=user-disabled"), "The account was disabled", "Enable account", "suspended")
	contains(t, e.change(path+"/enable", nil, path+"?done=user-enabled"), "The account was enabled")
	contains(t, e.change(path+"/revoke-api-tokens", nil, path+"?done=api-revoked"), "API tokens were revoked")
	if e.count(`SELECT count(*) FROM magnetico_web.rss_tokens WHERE revoked_at IS NULL`) != 1 {
		t.Fatal("revoking API tokens touched RSS tokens")
	}
	contains(t, e.change(path+"/revoke-rss-tokens", nil, path+"?done=rss-revoked"), "RSS tokens were revoked")

	for _, bad := range []string{"", "0", "1001", "x"} {
		e.refused(path+"/add-invites", url.Values{"count": {bad}}, http.StatusBadRequest, "from 1 to 1000")
	}
	page := e.change(path+"/add-invites", url.Values{"count": {"3"}}, path+"?done=invites-added")
	contains(t, page, "Their owner finds them on the account page", "Revoke unused invitations (3)")
	var code string
	if err := e.pool.QueryRow(e.ctx, `SELECT code FROM magnetico_web.invites LIMIT 1`).Scan(&code); err != nil {
		t.Fatal(err)
	}
	lacks(t, page, code)

	one := e.count(`SELECT min(id) FROM magnetico_web.invites`)
	revoke := "/admin/invitations/" + strconv.Itoa(one) + "/revoke"
	contains(t, e.get(revoke+"?user="+num(eve)), `href="`+path+`"`)
	contains(t, e.change(revoke+"?user="+num(eve), nil, path+"?done=invite-revoked"), "The invitation was revoked")
	e.refused(revoke, nil, http.StatusConflict, "already revoked")
	two := e.count(`SELECT min(id) FROM magnetico_web.invites WHERE revoked_at IS NULL`)
	contains(t, e.change("/admin/invitations/"+strconv.Itoa(two)+"/revoke", nil, "/admin/invitations?done=invite-revoked"), "The invitation was revoked")
	contains(t, e.change(path+"/revoke-invites", nil, path+"?done=invites-revoked"), "unused invitations were revoked")
	if e.count(`SELECT count(*) FROM magnetico_web.invites WHERE revoked_at IS NULL`) != 0 {
		t.Fatal("unused invitations remain")
	}

	e.refused("/admin/users/"+num(e.rootID)+"/disable", nil, http.StatusConflict, "your own account")
	e.refused("/admin/users/999999/disable", nil, http.StatusNotFound, "")
	e.refused("/admin/invitations/999999/revoke", nil, http.StatusNotFound, "")
	// An unknown notice shows nothing.
	lacks(t, e.get(path+"?done=%3Cscript%3E"), "callout-success", "<script>alert")
}

func TestThePasswordLinkIsShownOnce(t *testing.T) {
	e := newActionEnv(t)
	eve := e.user("eve")
	rec := e.do("POST", "/admin/users/"+num(eve)+"/password-link", url.Values{})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	h := rec.Header()
	if h.Get("Cache-Control") != "private, no-store" || h.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers %v", h)
	}
	page := rec.Body.String()
	link := regexp.MustCompile(`https://magnet\.example\.org/password/setup/[A-Za-z0-9_-]+`).FindString(page)
	if link == "" {
		t.Fatalf("no link on the page:\n%s", page)
	}
	contains(t, page, `data-copy="`+link+`"`, "only time the link is shown", "API tokens, RSS tokens and RSS URLs stop working",
		`href="/admin/users/`+num(eve)+`"`)
	lacks(t, e.get("/admin/users/"+num(eve)), link)
}

// A role without the privilege gets an explanation, not a server error.
func TestAChangeWithoutTheDatabasePrivilegeIsExplained(t *testing.T) {
	var eve int64
	e := newActionEnv(t, func(e *actionEnv) {
		eve = e.user("eve")
		role := pgtest.QuoteIdent("adm_" + pgtest.RandomSuffix())
		e.exec(`CREATE ROLE ` + role + ` LOGIN`)
		t.Cleanup(func() {
			_, _ = e.pool.Exec(context.Background(), `DROP OWNED BY `+role)
			_, _ = e.pool.Exec(context.Background(), `DROP ROLE `+role)
		})
		e.exec(`GRANT USAGE ON SCHEMA magnetico_web TO ` + role)
		e.exec(`GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_web TO ` + role)
		cfg, err := pgxpool.ParseConfig(e.dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.User = strings.Trim(role, `"`)
		pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		e.actions.Manager = manage.New(manage.Config{Accounts: accounts.New(pool), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	})
	e.refused("/admin/users/"+num(eve)+"/disable", nil, http.StatusConflict, "lacks the privilege")
	if e.count(`SELECT count(*) FROM magnetico_web.users WHERE active`) != 2 {
		t.Fatal("the account was disabled")
	}
}
