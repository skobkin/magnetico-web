package data

import (
	"errors"
	"testing"

	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
)

// One account's page reads its profile, tokens and invitations through a role
// that cannot read a password hash, a token digest or an invitation code.
func TestUserDetailReadsNoCredential(t *testing.T) {
	e := newEnv(t)
	e.users(2)
	var role string
	if err := e.rest.db.QueryRow(bg, `SELECT current_user`).Scan(&role); err != nil {
		t.Fatal(err)
	}
	q := pgtest.QuoteIdent(role)
	e.exec(`GRANT SELECT (id, user_id, label, created_at, last_used_at, expires_at, revoked_at) ON magnetico_web.api_tokens TO ` + q)
	e.exec(`GRANT SELECT (id, user_id, label, created_at, last_used_at, expires_at, revoked_at, legacy) ON magnetico_web.rss_tokens TO ` + q)

	var owner, other int64
	if err := e.pool.QueryRow(bg, `SELECT min(id), max(id) FROM magnetico_web.users`).Scan(&owner, &other); err != nil {
		t.Fatal(err)
	}
	e.exec(`INSERT INTO magnetico_web.invites (owner_id, code, used_by, used_at) VALUES ($1, repeat('u', 22), $2, now())`, owner, other)
	e.exec(`INSERT INTO magnetico_web.invites (owner_id, code) VALUES ($1, repeat('n', 22))`, owner)
	e.exec(`INSERT INTO magnetico_web.invites (owner_id, code, revoked_at) VALUES ($1, repeat('r', 22), now())`, owner)
	e.exec(`INSERT INTO magnetico_web.api_tokens (token_hash, user_id, label) VALUES (decode(repeat('01', 32), 'hex'), $1, 'cli')`, owner)
	e.exec(`INSERT INTO magnetico_web.api_tokens (token_hash, user_id, revoked_at) VALUES (decode(repeat('02', 32), 'hex'), $1, now())`, owner)
	e.exec(`INSERT INTO magnetico_web.rss_tokens (token_hash, user_id, legacy) VALUES (decode(repeat('03', 32), 'hex'), $1, true)`, owner)

	u, err := e.rest.User(bg, admin, owner)
	if err != nil {
		t.Fatal(err)
	}
	if u.ID != owner || u.Username != "user0001" || u.Role != "admin" || !u.Active || u.InvitedBy != "" {
		t.Fatalf("profile %+v", u.UserRow)
	}
	if len(u.API) != 2 || u.API[1].Label != "cli" || u.API[0].RevokedAt == nil || len(u.RSS) != 1 || !u.RSS[0].Legacy {
		t.Fatalf("tokens %+v %+v", u.API, u.RSS)
	}
	if u.LiveAPI != 1 || u.LiveRSS != 1 || u.UnusedInvites != 1 || len(u.Invites) != 3 {
		t.Fatalf("counts %d %d %d %d", u.LiveAPI, u.LiveRSS, u.UnusedInvites, len(u.Invites))
	}
	if i := u.Invites[2]; i.Status != "used" || i.UsedBy != "user0002" || i.UsedByID != other {
		t.Fatalf("used invitation %+v", i)
	}
	second, err := e.rest.User(bg, admin, other)
	if err != nil || second.InvitedBy != "user0001" || second.InvitedByID != owner {
		t.Fatalf("invited user %+v %v", second.UserRow, err)
	}
	if _, err := e.rest.User(bg, admin, 999999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	if _, err := e.rest.User(bg, access.Principal{}, owner); !errors.Is(err, access.ErrForbidden) {
		t.Fatalf("no principal: %v", err)
	}
}
