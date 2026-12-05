package auth

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/server"
)

// AdminForm is the administrator section's only state-changing class: a
// session, the CSRF token, the role, in that order, and a Principal behind them.
func TestAdminFormGuard(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	var ran int
	var actor access.Principal
	e.srv.Router().Handle("POST /admin/probe", server.KindRequest, server.AdminForm, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ran++
		actor, _ = access.FromContext(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	admin := e.mkUser("root", "the right password")
	if err := e.store.SetRole(tctx(t), "root", "admin"); err != nil {
		t.Fatal(err)
	}
	e.mkUser("plain", "the right password")

	refused := func(what string, res *http.Response, status int) {
		t.Helper()
		if res.StatusCode != status {
			t.Errorf("%s: %d, want %d", what, res.StatusCode, status)
		}
		if ran != 0 {
			t.Fatalf("%s: the handler ran", what)
		}
	}

	refused("anonymous", e.client().post("/admin/probe", url.Values{}), http.StatusSeeOther)

	plain := e.client()
	plain.signIn("plain", "the right password")
	plain.get("/")
	plainToken := plain.token()
	refused("not an administrator", plain.post("/admin/probe", url.Values{"csrf_token": {plainToken}}), http.StatusForbidden)

	c := e.client()
	c.signIn("root", "the right password")
	c.get("/")
	token := c.token()
	refused("no token", c.post("/admin/probe", url.Values{}), http.StatusForbidden)
	refused("another session's token", c.post("/admin/probe", url.Values{"csrf_token": {plainToken}}), http.StatusForbidden)
	refused("cross-origin", c.do("POST", "/admin/probe", url.Values{"csrf_token": {token}},
		http.Header{"Origin": {"https://evil.example.org"}}), http.StatusForbidden)

	if res := c.post("/admin/probe", url.Values{"csrf_token": {token}}); res.StatusCode != http.StatusNoContent || ran != 1 {
		t.Fatalf("administrator with a token: %d, ran %d", res.StatusCode, ran)
	}
	if !actor.Valid() || actor.UserID() != admin.ID {
		t.Fatalf("principal = %+v, want user %d", actor, admin.ID)
	}

	// A disabled administrator is refused on the very next request.
	e.exec(`UPDATE magnetico_web.users SET role = 'user' WHERE username = 'root'`)
	ran = 0
	refused("demoted", c.post("/admin/probe", url.Values{"csrf_token": {token}}), http.StatusForbidden)
}
