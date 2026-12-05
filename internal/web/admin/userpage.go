package admin

import (
	"net/http"
	"strconv"

	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
)

type tokenView struct{ Label, Created, LastUsed, Expires, State, StateClass string }

type tokenCard struct {
	Title, Caption string
	Items          []tokenView
	Revoke         *confirmation // nil: nothing to revoke
}

type userPageData struct {
	chrome
	User    userView
	Self    bool
	Enable  string // the POST target of "Enable account"; empty if enabled
	Actions []confirmation
	Tokens  []tokenCard
	Invites []invitationView
	// MoreInvites: the account has more invitations than the page lists.
	MoreInvites   bool
	InviteActions []confirmation
}

func tokenState(t data.TokenRow, ownerActive bool) (string, string) {
	switch {
	case t.RevokedAt != nil:
		return "revoked", "error"
	case t.Expired:
		return "expired", "warning"
	case !ownerActive:
		return "suspended", "warning"
	}
	return "active", "ok"
}

func buildTokenCard(title string, rows []data.TokenRow, ownerActive bool) tokenCard {
	card := tokenCard{Title: title, Caption: title + " of the account"}
	for _, t := range rows {
		label := orDash(t.Label)
		if t.Legacy {
			label = "legacy token"
		}
		v := tokenView{Label: label, Created: ts(t.CreatedAt), LastUsed: optTS(t.LastUsedAt), Expires: optTS(t.ExpiresAt)}
		v.State, v.StateClass = tokenState(t, ownerActive)
		card.Items = append(card.Items, v)
	}
	return card
}

func buildUserPage(c chrome, p access.Principal, u data.UserDetail) userPageData {
	pg := userPageData{chrome: c, User: buildUserView(u.UserRow), Self: u.ID == p.UserID()}
	if !u.Active {
		pg.Enable = userPath(u.ID) + "/enable"
	} else if !pg.Self {
		pg.Actions = append(pg.Actions, disableConfirmation(u, c.CSRFToken))
	}
	pg.Actions = append(pg.Actions, passwordLinkConfirmation(u, c.CSRFToken))

	api := buildTokenCard("API tokens", u.API, u.Active)
	if u.LiveAPI > 0 {
		r := revokeAPIConfirmation(u, c.CSRFToken)
		api.Revoke = &r
	}
	rss := buildTokenCard("RSS tokens", u.RSS, u.Active)
	if u.LiveRSS > 0 {
		r := revokeRSSConfirmation(u, c.CSRFToken)
		rss.Revoke = &r
	}
	pg.Tokens = []tokenCard{api, rss}

	pg.InviteActions = []confirmation{addInvitesConfirmation(u, c.CSRFToken)}
	if u.UnusedInvites > 0 {
		r := revokeInvitesConfirmation(u, c.CSRFToken)
		r.Label += " (" + strconv.FormatInt(u.UnusedInvites, 10) + ")"
		pg.InviteActions = append(pg.InviteActions, r)
	}
	for _, i := range u.Invites {
		v := buildInvitationView(i)
		if i.UsedBy == "" && i.RevokedAt == nil {
			r := revokeInvitationConfirmation(i.ID, userPath(u.ID), "?user="+strconv.FormatInt(u.ID, 10), c.CSRFToken)
			v.Revoke = &r
		}
		pg.Invites = append(pg.Invites, v)
	}
	pg.MoreInvites = len(u.Invites) == data.PageSize
	return pg
}

func (h *Handlers) userPage(w http.ResponseWriter, r *http.Request) {
	p, u, ok := h.readUser(w, r)
	if !ok {
		return
	}
	h.render(w, r, http.StatusOK, "admin_user", buildUserPage(withNotice(h.chrome(r, "users"), r), p, u))
}
