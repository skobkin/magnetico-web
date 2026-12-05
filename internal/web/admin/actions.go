package admin

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/internal/web/ui"
)

// The changes of the administrator section (#94). Each has one URL: a GET
// (Admin) shows the confirmation page that works without scripts, a POST of
// the same URL (AdminForm) makes the change through manage. A success
// redirects with ?done=; a shown-once secret is the answer of the POST itself.

// Actions is what the changes need.
type Actions struct {
	Manager *manage.Manager
	// PublicBase is the configured PUBLIC_URL; every shown link is built from it.
	PublicBase *url.URL
}

// confirmation is a change that asks to be confirmed: the trigger and the
// dialog of the page it stands on, and the page of its own URL.
type confirmation struct {
	ID        string // of the dialog, unique on a page
	Action    string // the URL of the confirmation page and of the POST
	Label     string // of the trigger
	Title     string
	Text      string
	Confirm   string // of the submit button
	Back      string // of the cancel link
	CSRFToken string
	Count     bool // asks for a number of invitations
}

type confirmPage struct {
	chrome
	C confirmation
}

type secretField struct{ Label, Value string }

type secretPageData struct {
	chrome
	Title   string
	Warning string
	Fields  []secretField
	Notes   []string
	Back    string
}

// notices are the success messages of a redirect; an unknown slug shows nothing.
var notices = map[string]string{
	"user-disabled":   "The account was disabled and its sessions ended. Its tokens and invitations are suspended until it is enabled.",
	"user-enabled":    "The account was enabled.",
	"api-revoked":     "The account's API tokens were revoked.",
	"rss-revoked":     "The account's RSS tokens were revoked.",
	"invites-added":   "The invitations were created. Their owner finds them on the account page.",
	"invites-revoked": "The unused invitations were revoked.",
	"invite-revoked":  "The invitation was revoked.",

	"crawler-disabled": "The crawler was disabled. " + propagation,
	"crawler-enabled":  "The crawler was enabled. " + propagation,

	"tracker-added":   "The tracker was added.",
	"tracker-updated": "The tracker was saved.",
	"tracker-removed": "The tracker was removed.",
	"check-started":   "The check was started. Reload the page in a minute to see the results.",
}

// withNotice adds the success callout of the redirect that led here.
func withNotice(c chrome, r *http.Request) chrome {
	if text := notices[r.URL.Query().Get("done")]; text != "" {
		n := ui.Note(ui.CalloutSuccess, text)
		n.Dismissible = true
		c.Callouts = append(c.Callouts, n)
	}
	return c
}

func withError(c chrome, text string) chrome {
	if text != "" {
		c.Callouts = append(c.Callouts, ui.Note(ui.CalloutError, text))
	}
	return c
}

// seeOther answers a change with a redirect to the page that shows its result.
func seeOther(w http.ResponseWriter, location string) {
	noStore(w)
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}

// secret shows a credential once: not stored, no referrer, and without the
// layout's other callouts, whose actions leave the page.
func (h *Handlers) secret(w http.ResponseWriter, r *http.Request, pg secretPageData) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	pg.Callouts = nil
	h.render(w, r, http.StatusOK, "admin_secret", pg)
}

// link is an absolute URL of this service.
func (h *Handlers) link(path string) string {
	return strings.TrimRight(h.actions.PublicBase.String(), "/") + path
}

// pathID is the positive decimal id of the request path.
func pathID(r *http.Request) (int64, bool) {
	s := r.PathValue("id")
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil && n > 0 && s == strconv.FormatInt(n, 10)
}

// deniedByDatabase reports a missing privilege of the web database role.
func deniedByDatabase(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

const noPrivilege = "The web database role lacks the privilege for this change (see docs/web-deployment.md)."

// refusal is the status and fixed text of a change that was refused; ok is
// false for a failure that is not a refusal.
func refusal(err error) (status int, text string, ok bool) {
	switch {
	case errors.Is(err, manage.ErrSelf):
		return http.StatusConflict, "You cannot disable your own account.", true
	case errors.Is(err, accounts.ErrInvalid):
		return http.StatusBadRequest, "The value is not valid: enter a whole number from 1 to 1000.", true
	case errors.Is(err, accounts.ErrConflict):
		return http.StatusConflict, "Another change happened at the same time. Try again.", true
	case deniedByDatabase(err):
		return http.StatusConflict, noPrivilege, true
	}
	return 0, "", false
}

func (h *Handlers) installActions(rt *server.Router) {
	read := func(pattern string, fn http.HandlerFunc) {
		rt.Handle(pattern, server.KindRequest, server.Admin, fn)
	}
	change := func(pattern string, fn http.HandlerFunc) {
		rt.Handle(pattern, server.KindRequest, server.AdminForm, fn)
	}

	read("GET /admin/users/{id}", h.userPage)
	change("POST /admin/users/{id}/enable", h.userChange("user-enabled", func(r *http.Request, p access.Principal, id int64) error {
		return h.actions.Manager.EnableUser(r.Context(), p, id)
	}))

	read("GET /admin/users/{id}/disable", h.userConfirm(disableConfirmation))
	change("POST /admin/users/{id}/disable", h.userChange("user-disabled", func(r *http.Request, p access.Principal, id int64) error {
		return h.actions.Manager.DisableUser(r.Context(), p, id)
	}))

	read("GET /admin/users/{id}/password-link", h.userConfirm(passwordLinkConfirmation))
	change("POST /admin/users/{id}/password-link", h.passwordLink)

	read("GET /admin/users/{id}/revoke-api-tokens", h.userConfirm(revokeAPIConfirmation))
	change("POST /admin/users/{id}/revoke-api-tokens", h.userChange("api-revoked", func(r *http.Request, p access.Principal, id int64) error {
		_, err := h.actions.Manager.RevokeAPITokens(r.Context(), p, id)
		return err
	}))

	read("GET /admin/users/{id}/revoke-rss-tokens", h.userConfirm(revokeRSSConfirmation))
	change("POST /admin/users/{id}/revoke-rss-tokens", h.userChange("rss-revoked", func(r *http.Request, p access.Principal, id int64) error {
		_, err := h.actions.Manager.RevokeRSSTokens(r.Context(), p, id)
		return err
	}))

	read("GET /admin/users/{id}/add-invites", h.userConfirm(addInvitesConfirmation))
	change("POST /admin/users/{id}/add-invites", h.userChange("invites-added", func(r *http.Request, p access.Principal, id int64) error {
		n, err := strconv.Atoi(r.PostFormValue("count"))
		if err != nil {
			n = 0 // refused by the store like any other number out of range
		}
		return h.actions.Manager.AddInvites(r.Context(), p, id, n)
	}))

	read("GET /admin/users/{id}/revoke-invites", h.userConfirm(revokeInvitesConfirmation))
	change("POST /admin/users/{id}/revoke-invites", h.userChange("invites-revoked", func(r *http.Request, p access.Principal, id int64) error {
		_, err := h.actions.Manager.RevokeUnusedInvites(r.Context(), p, id)
		return err
	}))

	read("GET /admin/invitations/{id}/revoke", h.invitationConfirm)
	change("POST /admin/invitations/{id}/revoke", h.revokeInvitation)
}

// ---- accounts -------------------------------------------------------------------------------

func userPath(id int64) string { return "/admin/users/" + strconv.FormatInt(id, 10) }

func userConfirmation(u data.UserDetail, csrf, slug, label, title, text, confirm string) confirmation {
	return confirmation{ID: slug, Action: userPath(u.ID) + "/" + slug, Label: label, Title: title, Text: text,
		Confirm: confirm, Back: userPath(u.ID), CSRFToken: csrf}
}

func disableConfirmation(u data.UserDetail, csrf string) confirmation {
	return userConfirmation(u, csrf, "disable", "Disable account", "Disable "+u.Username+"?",
		"The account cannot sign in until it is enabled and its sessions end now. Its API tokens, RSS tokens and unused invitations are suspended, not revoked.",
		"Disable account")
}

func passwordLinkConfirmation(u data.UserDetail, csrf string) confirmation {
	return userConfirmation(u, csrf, "password-link", "Reset password", "Issue a password link for "+u.Username+"?",
		"A single-use link replaces any earlier one and is shown to you once. When it is used, the account's sessions, API tokens, RSS tokens and RSS URLs stop working and a pending email confirmation is cancelled.",
		"Issue the link")
}

func revokeAPIConfirmation(u data.UserDetail, csrf string) confirmation {
	return userConfirmation(u, csrf, "revoke-api-tokens", "Revoke all API tokens", "Revoke the API tokens of "+u.Username+"?",
		"Every API token of the account stops working. This cannot be undone.", "Revoke API tokens")
}

func revokeRSSConfirmation(u data.UserDetail, csrf string) confirmation {
	return userConfirmation(u, csrf, "revoke-rss-tokens", "Revoke all RSS tokens", "Revoke the RSS tokens of "+u.Username+"?",
		"Every RSS token and feed URL of the account stops working. This cannot be undone.", "Revoke RSS tokens")
}

func addInvitesConfirmation(u data.UserDetail, csrf string) confirmation {
	c := userConfirmation(u, csrf, "add-invites", "Add invitations", "Add invitations for "+u.Username+"?",
		"Each invitation lets one person register. The account's owner finds the links on the account page; they are not shown here.",
		"Create invitations")
	c.Count = true
	return c
}

func revokeInvitesConfirmation(u data.UserDetail, csrf string) confirmation {
	return userConfirmation(u, csrf, "revoke-invites", "Revoke unused invitations", "Revoke the unused invitations of "+u.Username+"?",
		"No unused invitation of the account can be used to register any more. This cannot be undone.", "Revoke invitations")
}

// readUser reads the account of the request path; ok=false means the response
// was written.
func (h *Handlers) readUser(w http.ResponseWriter, r *http.Request) (access.Principal, data.UserDetail, bool) {
	var u data.UserDetail
	p, ok := h.principal(w, r, false)
	if !ok {
		return p, u, false
	}
	id, ok := pathID(r)
	if !ok {
		h.badRequest(w, r)
		return p, u, false
	}
	u, err := h.store.User(r.Context(), p, id)
	if err != nil {
		h.failed(w, r, err)
		return p, u, false
	}
	return p, u, true
}

// failed answers an error that has no page of its own.
func (h *Handlers) failed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, data.ErrNotFound) || errors.Is(err, accounts.ErrNotFound) {
		noStore(w)
		h.srv.ErrorPage(w, r, http.StatusNotFound)
		return
	}
	h.unavailable(w, r, err)
}

func (h *Handlers) userConfirm(build func(data.UserDetail, string) confirmation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, u, ok := h.readUser(w, r)
		if !ok {
			return
		}
		c := h.chrome(r, "users")
		h.render(w, r, http.StatusOK, "admin_confirm", confirmPage{chrome: c, C: build(u, c.CSRFToken)})
	}
}

// userChange runs a change of the account of the request path.
func (h *Handlers) userChange(done string, run func(*http.Request, access.Principal, int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, ok := h.principal(w, r, false)
		if !ok {
			return
		}
		id, ok := pathID(r)
		if !ok {
			h.badRequest(w, r)
			return
		}
		if err := run(r, p, id); err != nil {
			h.userFailed(w, r, p, id, err)
			return
		}
		seeOther(w, userPath(id)+"?done="+done)
	}
}

// userFailed shows the account page with the reason a change was refused.
func (h *Handlers) userFailed(w http.ResponseWriter, r *http.Request, p access.Principal, id int64, err error) {
	status, text, ok := refusal(err)
	if !ok {
		h.failed(w, r, err)
		return
	}
	u, err := h.store.User(r.Context(), p, id)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.render(w, r, status, "admin_user", buildUserPage(withError(h.chrome(r, "users"), text), p, u))
}

func (h *Handlers) passwordLink(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.readUser(w, r)
	if !ok {
		return
	}
	link, err := h.actions.Manager.IssuePasswordLink(r.Context(), p, u.ID)
	if err != nil {
		h.userFailed(w, r, p, u.ID, err)
		return
	}
	label := "Password reset link"
	if link.Purpose == accounts.PurposeSetup {
		label = "Password setup link"
	}
	pg := secretPageData{
		chrome: h.chrome(r, "users"), Title: label + " for " + u.Username,
		Warning: "This is the only time the link is shown. Copy it now and give it to the account's owner.",
		Fields:  []secretField{{label, h.link("/password/" + link.Purpose + "/" + link.Token)}},
		Notes: []string{
			"Single use, valid until " + ts(link.ExpiresAt) + " UTC.",
			"When it is used, the account's sessions, API tokens, RSS tokens and RSS URLs stop working and a pending email confirmation is cancelled.",
		},
		Back: userPath(u.ID),
	}
	if !link.OwnerActive {
		pg.Notes = append(pg.Notes, "The account is disabled: the link cannot be used until it is enabled.")
	}
	h.secret(w, r, pg)
}

// ---- invitations ----------------------------------------------------------------------------

// invitationBack is where a revocation returns to: the account page it was
// made from (?user=), else the invitations list.
func invitationBack(r *http.Request) (path, query string) {
	if s := r.URL.Query().Get("user"); s != "" {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return userPath(n), "?user=" + strconv.FormatInt(n, 10)
		}
	}
	return "/admin/invitations", ""
}

func revokeInvitationConfirmation(id int64, back, query, csrf string) confirmation {
	n := strconv.FormatInt(id, 10)
	return confirmation{ID: "revoke-invite-" + n, Action: "/admin/invitations/" + n + "/revoke" + query, Label: "Revoke",
		Title: "Revoke invitation " + n + "?", Text: "It can no longer be used to register. This cannot be undone.",
		Confirm: "Revoke invitation", Back: back, CSRFToken: csrf}
}

func (h *Handlers) invitationConfirm(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.principal(w, r, false); !ok {
		return
	}
	id, ok := pathID(r)
	if !ok {
		h.badRequest(w, r)
		return
	}
	back, query := invitationBack(r)
	c := h.chrome(r, "invitations")
	h.render(w, r, http.StatusOK, "admin_confirm", confirmPage{chrome: c, C: revokeInvitationConfirmation(id, back, query, c.CSRFToken)})
}

func (h *Handlers) revokeInvitation(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	id, ok := pathID(r)
	if !ok {
		h.badRequest(w, r)
		return
	}
	back, _ := invitationBack(r)
	out, err := h.actions.Manager.RevokeInvite(r.Context(), p, id)
	text := ""
	switch {
	case deniedByDatabase(err):
		text = noPrivilege
	case err != nil:
		h.failed(w, r, err)
		return
	case out == accounts.InviteAlreadyUsed:
		text = "That invitation was already used."
	case out == accounts.InviteAlreadyRevoked:
		text = "That invitation was already revoked."
	}
	if text != "" {
		h.render(w, r, http.StatusConflict, "message", ui.MessagePage{Heading: "Invitation not revoked", Message: text, LinkHref: back, LinkText: "Go back"})
		return
	}
	seeOther(w, back+"?done=invite-revoked")
}
