package auth

import (
	"net/http"

	"github.com/skobkin/magnetico-web/internal/web/ui"
)

// Chrome returns the shared frame of a signed-in page for a request that
// passed a Session guard, and the zero value otherwise. It carries the
// unverified-email warning when the user's stored address is not verified and
// the server can send email (#99). It makes no database query: the guard's
// session lookup already answered.
func Chrome(r *http.Request) ui.Chrome {
	au, ok := authedOf(r.Context())
	if !ok {
		return ui.Chrome{}
	}
	c := ui.Chrome{Username: au.Username, CSRFToken: SessionFormToken(r), IsAdmin: au.Role == "admin"}
	if au.emailUnverified && au.mailEnabled {
		c.Callouts = ui.Callouts{ui.UnverifiedEmailWarning(c.CSRFToken)}
	}
	return c
}
