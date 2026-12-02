package torrents

import (
	"fmt"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/apidocs"
)

// The unverified-email warning (#99) is on top of the signed-in pages of this
// package and of /api, which is installed here because this environment has
// the real session guard. It needs a stored unverified address and a server
// that can send email.
func TestUnverifiedEmailWarningOnSignedInPages(t *testing.T) {
	const title = "Verify or remove your email address"
	for _, recovery := range []bool{true, false} {
		name := "without SMTP"
		if recovery {
			name = "with SMTP"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, func(o *envOpts) { o.recovery = recovery })
			apidocs.Install(e.srv)
			id := e.seed("warning needle", 5, 1, nil)
			// Each page with the start of its own content.
			pages := []struct{ path, content string }{
				{"/", `<div class="page-intro`},
				{"/torrents", `<div class="page-intro`},
				{fmt.Sprintf("/torrents/%d", id), `<div class="detail-search`},
				{"/api", `<div class="page-intro`},
			}
			c := e.signedIn()
			for _, u := range []struct {
				name, email          string
				verified, unverified bool
			}{
				{name: "no address"},
				{name: "unverified", email: "alice@example.org", unverified: true},
				{name: "verified", email: "alice@example.org", verified: true},
			} {
				// The session lookup of every request reads the current state.
				e.exec(`UPDATE magnetico_web.users SET email = NULLIF($1, ''),
				    email_verified_at = CASE WHEN $2::boolean THEN now() END WHERE username = 'alice'`, u.email, u.verified)
				for _, p := range pages {
					if res := c.get(p.path); res.StatusCode != 200 {
						t.Fatalf("%s %s: %d", u.name, p.path, res.StatusCode)
					}
					if !strings.Contains(c.body, `<span class="header-user">alice</span>`) {
						t.Errorf("%s %s: no signed-in header", u.name, p.path)
					}
					if !recovery || !u.unverified {
						if strings.Contains(c.body, title) {
							t.Errorf("%s %s: unexpected warning", u.name, p.path)
						}
						continue
					}
					main := strings.Index(c.body, "<main")
					warning := strings.Index(c.body, title)
					content := strings.Index(c.body, p.content)
					if main < 0 || content < 0 || warning < main || warning > content {
						t.Errorf("%s %s: warning at %d, want between <main (%d) and the content (%d)",
							u.name, p.path, warning, main, content)
					}
				}
				if recovery && u.unverified {
					// The permanent warning stays above a page's error callout.
					c.get("/torrents?cursor=garbage")
					warning, failure := strings.Index(c.body, title), strings.Index(c.body, errorCallout)
					if warning < 0 || failure < warning {
						t.Errorf("warning at %d, error callout at %d", warning, failure)
					}
				}
			}
		})
	}
}
