package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/diagnostics"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/auth"
	"github.com/skobkin/magnetico-web/internal/web/password"
	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/internal/web/ui"
	"github.com/skobkin/magnetico-web/internal/web/webschema"
	"github.com/skobkin/magnetico-web/persistence"
)

// calloutHTML is the markup of a one-paragraph callout without a role, which
// is what the migrated notices are.
func calloutHTML(kind, icon, paragraph string) string {
	return `<div class="callout callout-` + kind + `"><svg class="icon" aria-hidden="true" focusable="false"><use href="#i-` +
		icon + `"></use></svg><div class="callout-body"><p>` + paragraph + `</p></div></div>`
}

func warningHTML(paragraph string) string { return calloutHTML("warning", "alert", paragraph) }
func infoHTML(paragraph string) string    { return calloutHTML("info", "info", paragraph) }

func renderAdmin(t *testing.T, name string, pg any) string {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := newServer(t).Renderer().Render(rec, http.StatusOK, name, pg); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	if strings.Contains(body, `class="notice`) {
		t.Errorf("%s still renders a notice block", name)
	}
	return body
}

// stackAndContent splits a rendered admin page into its callout stack and
// everything from the page intro on.
func stackAndContent(t *testing.T, body string) (stack, content string) {
	t.Helper()
	_, rest, ok := strings.Cut(body, `<div class="callout-stack">`)
	if !ok {
		t.Fatalf("no callout stack:\n%s", body)
	}
	stack, content, ok = strings.Cut(rest, `<div class="page-intro`)
	if !ok {
		t.Fatalf("no page intro after the stack:\n%s", body)
	}
	stack, ok = strings.CutSuffix(strings.TrimSpace(stack), `</div>`)
	if !ok {
		t.Fatalf("the callout stack is not closed:\n%s", body)
	}
	return stack, content
}

const staleText = "The database could not be read just now; this is the last known state from T."

// Every page-level notice of the administrator pages is a callout of the stack,
// with its wording and its show/hide condition unchanged.
func TestAdminNoticesAreStackCallouts(t *testing.T) {
	t.Parallel()
	c := chrome{Chrome: ui.Chrome{IsAdmin: true}}
	stale := warningHTML(staleText)
	problem := warningHTML("the problem")
	noStats := warningHTML("Statistics are unavailable, so only the registry is shown (no activity).")
	disabled := infoHTML("The availability check is turned off (<code>MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false</code>), also for this page: " +
		"the results below come only from <code>magnetico web tracker check</code>.")
	never := infoHTML("No availability check has completed yet. The first scheduled check runs a few minutes after the web " +
		"service starts; if this notice stays, the web service log shows why (tracker check warnings).")
	old := warningHTML("The newest check result is from T, more than twice the check interval ago: the scheduled check may be " +
		"failing (see the web service log).")

	for _, tt := range []struct {
		name, page string
		data       any
		stack      string
		// marker is page content that is present unless hidden is set.
		marker string
		hidden bool
	}{
		{"overview quiet", "admin_overview", overviewPage{chrome: c}, "", `id="instances"`, false},
		{"overview", "admin_overview", overviewPage{chrome: c, Problem: "the problem", Stale: true, FetchedAt: "T"},
			problem + stale, `id="instances"`, false},
		{"crawlers quiet", "admin_crawlers", crawlersPage{chrome: c, StatsAvailable: true}, "", "<h2>States</h2>", false},
		{"crawlers stale without statistics", "admin_crawlers", crawlersPage{chrome: c, Stale: true, FetchedAt: "T"},
			stale + noStats, "<h2>States</h2>", false},
		{"crawlers problem", "admin_crawlers", crawlersPage{chrome: c, Problem: "the problem", Stale: true, FetchedAt: "T"},
			stale + problem, "<h2>States</h2>", true},
		{"crawler quiet", "admin_crawler", crawlerDetailPage{chrome: c, View: viewOverview}, "", `id="overview"`, false},
		{"crawler stale", "admin_crawler", crawlerDetailPage{chrome: c, View: viewOverview, Stale: true, FetchedAt: "T"},
			stale, `id="overview"`, false},
		{"crawler problem", "admin_crawler", crawlerDetailPage{chrome: c, View: viewOverview, Problem: "the problem", Stale: true, FetchedAt: "T"},
			stale + problem, `id="overview"`, true},
		{"quarantine quiet", "admin_quarantine", quarantinePage{chrome: c}, "", "The quarantine is empty.", false},
		{"quarantine problem", "admin_quarantine", quarantinePage{chrome: c, Problem: "the problem"},
			problem, "The quarantine is empty.", true},
		{"trackers quiet", "admin_trackers", trackersPage{chrome: c}, "", "The tracker list is empty.", false},
		{"trackers disabled", "admin_trackers", trackersPage{chrome: c, CheckDisabled: true}, disabled, "The tracker list is empty.", false},
		{"trackers never checked", "admin_trackers", trackersPage{chrome: c, NeverChecked: true}, never, "The tracker list is empty.", false},
		{"trackers stale", "admin_trackers", trackersPage{chrome: c, StaleSince: "T"}, old, "The tracker list is empty.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stack, content := stackAndContent(t, renderAdmin(t, tt.page, tt.data))
			if stack != tt.stack {
				t.Errorf("stack:\n%s\nwant:\n%s", stack, tt.stack)
			}
			if strings.Contains(content, `class="callout `) {
				t.Error("a callout outside the stack")
			}
			if strings.Contains(content, tt.marker) == tt.hidden {
				t.Errorf("content %q: want hidden = %v", tt.marker, tt.hidden)
			}
		})
	}
}

// The several-sessions warning is contextual: it stays where its figures are.
func TestMultiSessionWarningStaysInPlace(t *testing.T) {
	t.Parallel()
	want := warningHTML("Buckets of the last 24 hours have contributions from several sessions: restarts, or more than one " +
		"process using this crawler&#39;s credential. Their rates and gauges are not shown; their counts are.")
	for _, tt := range []struct{ view, before, after string }{
		{viewOverview, `<nav class="tabs`, `id="overview"`},
		{viewCharts, `<nav class="tabs`, "There are no charts"},
		{viewDetails, `id="telemetry"`, `</section>`},
	} {
		pg := crawlerDetailPage{chrome: chrome{Tabs: tabs("crawlers")}, View: tt.view, MultiSession: true}
		stack, content := stackAndContent(t, renderAdmin(t, "admin_crawler", pg))
		if stack != "" || strings.Count(content, want) != 1 {
			t.Fatalf("%s: stack %q, want one in-place warning:\n%s", tt.view, stack, content)
		}
		_, rest, ok := strings.Cut(content, tt.before)
		at := strings.Index(rest, want)
		if !ok || at < 0 || strings.Index(rest, tt.after) < at {
			t.Errorf("%s: the warning is not between %q and %q", tt.view, tt.before, tt.after)
		}
		pg.MultiSession = false
		if body := renderAdmin(t, "admin_crawler", pg); strings.Contains(body, "several sessions") {
			t.Errorf("%s: the warning without several sessions", tt.view)
		}
	}
}

// adminEnv is the administrator section behind the real authentication, over a
// database with only the library and web schemas.
type adminEnv struct {
	t         *testing.T
	ctx       context.Context
	pool      *pgxpool.Pool
	store     *accounts.Store
	passwords *password.Service
}

var testLifetimes = accounts.SessionLifetimes{Idle: time.Hour, Absolute: time.Hour, Remember: time.Hour}

// adminPages are all the administrator HTML pages.
var adminPages = []string{"/admin", "/admin/crawlers", "/admin/crawlers/00000000-0000-4000-8000-000000000000",
	"/admin/quarantine", "/admin/users", "/admin/invitations", "/admin/trackers"}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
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
	return &adminEnv{t: t, ctx: ctx, pool: pool, store: accounts.New(pool),
		passwords: password.NewService(password.NewLimiter(1, 30*time.Second), password.Params{Memory: 64, Time: 1, Threads: 1})}
}

// signIn creates an administrator and a session of theirs, and returns the
// session cookie value.
func (e *adminEnv) signIn(name, email string, verified bool) string {
	e.t.Helper()
	created, err := e.store.CreateUser(e.ctx, accounts.CreateUserParams{Username: name, Email: email})
	if err != nil {
		e.t.Fatal(err)
	}
	hash, err := e.passwords.Hash(e.ctx, "the right password")
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.store.CompletePasswordLink(e.ctx, created.Setup.Token, accounts.PurposeSetup, hash); err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.SetRole(e.ctx, name, "admin"); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.pool.Exec(e.ctx, `UPDATE magnetico_web.users SET email_verified_at = CASE WHEN $2::boolean THEN now() END
        WHERE username = $1`, name, verified); err != nil {
		e.t.Fatal(err)
	}
	cred, err := e.store.LoginCredential(e.ctx, name)
	if err != nil || cred.Hash == nil {
		e.t.Fatalf("credential: %v", err)
	}
	res, err := e.store.CompleteLogin(e.ctx, accounts.LoginParams{UserID: cred.UserID, VerifiedHash: *cred.Hash, Lifetimes: testLifetimes})
	if err != nil {
		e.t.Fatal(err)
	}
	return res.Token
}

// server installs authentication and the administrator section.
func (e *adminEnv) server(mailEnabled bool, diag *diagnostics.Set) *server.Server {
	e.t.Helper()
	srv := newServer(e.t)
	if _, err := auth.Install(srv, auth.Config{Store: e.store, Verifier: e.passwords, Lifetimes: testLifetimes, RecoveryLink: mailEnabled}); err != nil {
		e.t.Fatal(err)
	}
	Install(srv, stats.NewService(e.pool), data.New(e.pool), TrackerCheck{}, diag, Actions{Manager: manage.New(manage.Config{})})
	return srv
}

// get requests path with the session and returns the body of the 200 answer.
func (e *adminEnv) get(srv *server.Server, session, path string) string {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodGet, "https://magnet.example.org"+path, nil)
	req.RemoteAddr = "203.0.113.9:1"
	req.AddCookie(&http.Cookie{Name: "__Host-magnetico_session", Value: session})
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("%s: status %d\n%s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// A signed-in administrator with an unverified address sees the warning on
// every administrator page when the server can send email, and only then (#99).
func TestAdminPagesWarnAboutAnUnverifiedEmail(t *testing.T) {
	e := newAdminEnv(t)
	users := []struct {
		name, session string
		unverified    bool
	}{
		{"unverified", e.signIn("unverified", "unverified@example.org", false), true},
		{"verified", e.signIn("verified", "verified@example.org", true), false},
		{"noaddress", e.signIn("noaddress", "", false), false},
	}

	const title = `<p class="callout-title">Verify or remove your email address</p>`
	for _, mailEnabled := range []bool{true, false} {
		srv := e.server(mailEnabled, nil)
		for _, u := range users {
			for _, path := range adminPages {
				body := e.get(srv, u.session, path)
				// The frame the pages share is still filled.
				for _, s := range []string{`<span class="header-user">` + u.name + `</span>`, `<a href="/admin">Admin</a>`, `name="csrf_token" value="`} {
					if !strings.Contains(body, s) {
						t.Errorf("%s %s: page lacks %q", u.name, path, s)
					}
				}
				want := 0
				if mailEnabled && u.unverified {
					want = 1
				}
				stack, _ := stackAndContent(t, body)
				if got := strings.Count(body, title); got != want || strings.Count(stack, title) != want {
					t.Errorf("%s %s mail=%v: %d warnings, want %d in the stack", u.name, path, mailEnabled, got, want)
				}
				if want == 1 && !strings.HasPrefix(stack, `<div class="callout callout-warning">`) {
					t.Errorf("%s %s: the warning does not lead the stack: %s", u.name, path, stack)
				}
				// Besides the section's own changes (#94), the only POST forms are
				// the site frame's, sign-out and the warning's resend (web-v1 §11.6).
				if got := strings.Count(body, `method="post"`) - strings.Count(body, `method="post" action="/admin/`); got != 1+want ||
					strings.Count(body, `<form method="post" action="/logout">`) != 1 ||
					strings.Count(body, `<form method="post" action="/account/email/resend">`) != want {
					t.Errorf("%s %s mail=%v: %d POST forms, want sign-out and %d resend", u.name, path, mailEnabled, got, want)
				}
			}
		}
	}
}
