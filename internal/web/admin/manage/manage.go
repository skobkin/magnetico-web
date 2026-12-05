// Package manage performs the changes of the administrator section (#94).
// Every change goes through it: it takes the access.Principal that only the
// guard grants, runs the change as one transaction of the store that owns the
// data and logs the actor, the action, its target and the outcome. A log line
// never holds a secret, a link, a code or a URL. An audit record (#95) belongs
// in the same transactions.
package manage

import (
	"context"
	"errors"
	"log/slog"
	"strconv"

	"github.com/skobkin/magnetico-web/internal/crawlercred"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	webtrackers "github.com/skobkin/magnetico-web/internal/web/trackers"
)

// ErrSelf is an administrator disabling their own account.
var ErrSelf = errors.New("an administrator cannot disable their own account")

// Config holds what the changes are made with.
type Config struct {
	Accounts *accounts.Store
	// Crawlers writes magnetico_ingest.crawlers through the web database.
	Crawlers *crawlercred.Store
	// Trackers edits the public tracker list; TrackersChanged is called after
	// a change, so that this process serves the new list at once.
	Trackers        *webtrackers.Editor
	TrackersChanged func()
	// Checks runs tracker checks; nil when they are turned off.
	Checks Checker
	Logger *slog.Logger
}

// Manager performs the changes.
type Manager struct{ cfg Config }

// New returns a Manager.
func New(cfg Config) *Manager { return &Manager{cfg: cfg} }

// act checks the administrator, runs fn and logs the outcome.
func (m *Manager) act(ctx context.Context, p access.Principal, action, target string, fn func() error) error {
	return m.actNew(ctx, p, action, func() (string, error) { return target, fn() })
}

// actNew is act for a change that names its target only when it is done.
func (m *Manager) actNew(ctx context.Context, p access.Principal, action string, fn func() (target string, err error)) error {
	if err := p.Check(); err != nil {
		return err
	}
	target, err := fn()
	outcome, level := "ok", slog.LevelInfo
	if err != nil {
		outcome, level = "failed", slog.LevelWarn
	}
	m.cfg.Logger.Log(ctx, level, "admin action", "action", action, "actor_id", p.UserID(), "target", target, "outcome", outcome)
	return err
}

func id(n int64) string { return strconv.FormatInt(n, 10) }

// DisableUser disables the account (web-v1 §4.7).
func (m *Manager) DisableUser(ctx context.Context, p access.Principal, user int64) error {
	return m.act(ctx, p, "user.disable", id(user), func() error {
		if user == p.UserID() {
			return ErrSelf
		}
		_, err := m.cfg.Accounts.DisableByID(ctx, user)
		return err
	})
}

// EnableUser enables the account.
func (m *Manager) EnableUser(ctx context.Context, p access.Principal, user int64) error {
	return m.act(ctx, p, "user.enable", id(user), func() error { return m.cfg.Accounts.EnableByID(ctx, user) })
}

// IssuePasswordLink replaces the account's setup or reset link. The caller
// shows it once.
func (m *Manager) IssuePasswordLink(ctx context.Context, p access.Principal, user int64) (link accounts.Link, err error) {
	err = m.act(ctx, p, "user.password-link", id(user), func() (e error) {
		link, e = m.cfg.Accounts.IssuePasswordLinkByID(ctx, user)
		return e
	})
	return link, err
}

// AddInvites creates n invitations owned by the account. The codes are not
// returned: only their owner sees them (§4.9.1).
func (m *Manager) AddInvites(ctx context.Context, p access.Principal, user int64, n int) error {
	return m.act(ctx, p, "user.invites-add", id(user), func() error {
		_, err := m.cfg.Accounts.CreateInvitesByID(ctx, user, n, nil)
		return err
	})
}

// RevokeUnusedInvites revokes every unused invitation of the account.
func (m *Manager) RevokeUnusedInvites(ctx context.Context, p access.Principal, user int64) (n int64, err error) {
	err = m.act(ctx, p, "user.invites-revoke-unused", id(user), func() (e error) {
		n, e = m.cfg.Accounts.RevokeUnusedInvitesByID(ctx, user)
		return e
	})
	return n, err
}

// RevokeInvite revokes one invitation by its id.
func (m *Manager) RevokeInvite(ctx context.Context, p access.Principal, invite int64) (out accounts.RevokeOutcome, err error) {
	err = m.act(ctx, p, "invite.revoke", id(invite), func() (e error) {
		out, e = m.cfg.Accounts.RevokeInvite(ctx, invite)
		return e
	})
	return out, err
}

// RevokeAPITokens revokes every API token of the account.
func (m *Manager) RevokeAPITokens(ctx context.Context, p access.Principal, user int64) (n int64, err error) {
	err = m.act(ctx, p, "user.api-tokens-revoke", id(user), func() (e error) {
		n, e = m.cfg.Accounts.RevokeAPITokensByID(ctx, user)
		return e
	})
	return n, err
}

// RevokeRSSTokens revokes every RSS token of the account.
func (m *Manager) RevokeRSSTokens(ctx context.Context, p access.Principal, user int64) (n int64, err error) {
	err = m.act(ctx, p, "user.rss-tokens-revoke", id(user), func() (e error) {
		n, e = m.cfg.Accounts.RevokeRSSTokensByID(ctx, user)
		return e
	})
	return n, err
}
