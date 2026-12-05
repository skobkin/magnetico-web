package data

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
)

// ErrNotFound is a record that does not exist.
var ErrNotFound = errors.New("data: not found")

// TokenRow is an API or RSS token WITHOUT its digest.
type TokenRow struct {
	ID         int64
	Label      string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
	Expired    bool // by the database clock
	Legacy     bool // an RSS token migrated from the legacy application
}

// UserDetail is one account with what an administrator can act on. The lists
// hold the newest PageSize rows; the counts cover every row.
type UserDetail struct {
	UserRow
	API, RSS []TokenRow
	// LiveAPI and LiveRSS count the tokens not yet revoked.
	LiveAPI, LiveRSS int64
	Invites          []InvitationRow // owned by the account, newest first
	UnusedInvites    int64           // not used and not revoked
}

const userColumns = `u.id, u.username, COALESCE(u.email, ''), u.email_verified_at, u.active, u.role, u.created_at, u.last_login_at,
       COALESCE(inv.username, ''), COALESCE(inv.id, 0)`

// invitedBy joins the owner of the invitation an account used.
const invitedBy = ` LEFT JOIN LATERAL (SELECT o.id, o.username FROM magnetico_web.invites i JOIN magnetico_web.users o ON o.id = i.owner_id
       WHERE i.used_by = u.id ORDER BY i.id LIMIT 1) inv ON true`

func scanUser(row pgx.Row, u *UserRow) error {
	return row.Scan(&u.ID, &u.Username, &u.Email, &u.EmailVerifiedAt, &u.Active, &u.Role, &u.CreatedAt, &u.LastLoginAt, &u.InvitedBy, &u.InvitedByID)
}

// User reads one account.
func (s *Store) User(ctx context.Context, p access.Principal, id int64) (UserDetail, error) {
	var d UserDetail
	if err := p.Check(); err != nil {
		return d, err
	}
	err := scanUser(s.db.QueryRow(ctx, `SELECT `+userColumns+` FROM magnetico_web.users u`+invitedBy+` WHERE u.id = $1`, id), &d.UserRow)
	if errors.Is(err, pgx.ErrNoRows) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	if d.API, d.LiveAPI, err = s.tokens(ctx, "api_tokens", "false", id); err != nil {
		return d, err
	}
	if d.RSS, d.LiveRSS, err = s.tokens(ctx, "rss_tokens", "legacy", id); err != nil {
		return d, err
	}
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM magnetico_web.invites WHERE owner_id = $1 AND used_by IS NULL AND revoked_at IS NULL`, id).
		Scan(&d.UnusedInvites); err != nil {
		return d, err
	}
	d.Invites, err = s.invitations(ctx, `i.owner_id = $1`, id)
	if len(d.Invites) > PageSize {
		d.Invites = d.Invites[:PageSize]
	}
	return d, err
}

// tokens lists the newest tokens of one type and counts the unrevoked ones.
// table and legacy are fixed text of this file.
func (s *Store) tokens(ctx context.Context, table, legacy string, user int64) ([]TokenRow, int64, error) {
	var live int64
	if err := s.db.QueryRow(ctx, `SELECT count(*) FROM magnetico_web.`+table+` WHERE user_id = $1 AND revoked_at IS NULL`, user).Scan(&live); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.Query(ctx, `SELECT id, COALESCE(label, ''), created_at, last_used_at, expires_at, revoked_at,
       expires_at IS NOT NULL AND expires_at <= now(), `+legacy+`
FROM magnetico_web.`+table+` WHERE user_id = $1 ORDER BY id DESC LIMIT $2`, user, PageSize)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []TokenRow
	for rows.Next() {
		var t TokenRow
		if err := rows.Scan(&t.ID, &t.Label, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt, &t.Expired, &t.Legacy); err != nil {
			return nil, 0, err
		}
		out = append(out, t)
	}
	return out, live, rows.Err()
}
