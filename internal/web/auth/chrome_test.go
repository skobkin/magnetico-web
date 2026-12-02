package auth

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/internal/web/ui"
)

// chromeProbe registers a route of the access class that records what Chrome
// and SessionFormToken return behind that class's guard.
func (e *env) chromeProbe(path string, access server.Access) (got *ui.Chrome, token *string) {
	got, token = new(ui.Chrome), new(string)
	e.srv.Router().Handle("GET "+path, server.KindRequest, access, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		*got, *token = Chrome(r), SessionFormToken(r)
	}))
	return got, token
}

func TestChromeOutsideASessionIsZero(t *testing.T) {
	t.Parallel()
	if got := Chrome(httptest.NewRequest(http.MethodGet, "/", nil)); !reflect.DeepEqual(got, ui.Chrome{}) {
		t.Fatalf("Chrome without a session = %+v", got)
	}
}

// The warning needs both a stored unverified address and a server that can
// send email (#99); every session access class carries it.
func TestChromeThroughTheSessionGuards(t *testing.T) {
	const pw = "the right password"
	for _, recovery := range []bool{true, false} {
		name := "without SMTP"
		if recovery {
			name = "with SMTP"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(o *envOpts) { o.recovery = recovery })
			type probe struct {
				path  string
				got   *ui.Chrome
				token *string
			}
			var probes []probe
			for path, access := range map[string]server.Access{
				"/chrome-session": server.Session, "/chrome-session-json": server.SessionJSON,
				"/chrome-admin": server.Admin, "/chrome-admin-json": server.AdminJSON,
			} {
				got, token := e.chromeProbe(path, access)
				probes = append(probes, probe{path, got, token})
			}

			for _, u := range []struct {
				name, email       string
				verified, admin   bool
				unverifiedAddress bool
			}{
				{name: "noaddress", admin: true},
				{name: "unverified", email: "unverified@example.org", admin: true, unverifiedAddress: true},
				{name: "verified", email: "verified@example.org", verified: true, admin: true},
				{name: "plainuser", email: "plain@example.org", unverifiedAddress: true},
			} {
				e.mkUser(u.name, pw)
				if u.email != "" {
					e.exec(`UPDATE magnetico_web.users SET email = $2,
                        email_verified_at = CASE WHEN $3::boolean THEN now() END WHERE username = $1`, u.name, u.email, u.verified)
				}
				if u.admin {
					if err := e.store.SetRole(tctx(t), u.name, "admin"); err != nil {
						t.Fatal(err)
					}
				}
				c := e.client()
				c.signIn(u.name, pw)
				for _, p := range probes {
					*p.got, *p.token = ui.Chrome{}, ""
					res := c.get(p.path)
					if !u.admin && (p.path == "/chrome-admin" || p.path == "/chrome-admin-json") {
						if res.StatusCode != 403 {
							t.Fatalf("%s %s: status %d, want 403", u.name, p.path, res.StatusCode)
						}
						continue
					}
					if res.StatusCode != 200 || *p.token == "" {
						t.Fatalf("%s %s: status %d token %q", u.name, p.path, res.StatusCode, *p.token)
					}
					want := ui.Chrome{Username: u.name, CSRFToken: *p.token, IsAdmin: u.admin}
					if recovery && u.unverifiedAddress {
						want.Callouts = ui.Callouts{ui.UnverifiedEmailWarning(*p.token)}
					}
					if !reflect.DeepEqual(*p.got, want) {
						t.Errorf("%s %s: Chrome = %+v, want %+v", u.name, p.path, *p.got, want)
					}
				}
			}
		})
	}
}
