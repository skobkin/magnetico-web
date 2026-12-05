package manage

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/webschema"
	"github.com/skobkin/magnetico-web/persistence"
)

func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

type env struct {
	ctx   context.Context
	dsn   string
	pool  *pgxpool.Pool
	store *accounts.Store
	log   *bytes.Buffer
	m     *Manager
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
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
	e := &env{ctx: ctx, dsn: dsn, pool: pool, store: accounts.New(pool), log: &bytes.Buffer{}}
	e.m = New(Config{Accounts: e.store, Logger: slog.New(slog.NewTextHandler(e.log, nil))})
	return e
}

func (e *env) user(t *testing.T, name string) int64 {
	t.Helper()
	r, err := e.store.CreateUser(e.ctx, accounts.CreateUserParams{Username: name})
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

func (e *env) count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := e.pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestUserChangesAreLoggedWithTheActorAndNoSecret(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	admin := access.Grant(e.user(t, "root"), "root")
	id := e.user(t, "eve")

	if err := e.m.DisableUser(e.ctx, admin, id); err != nil {
		t.Fatal(err)
	}
	if err := e.m.EnableUser(e.ctx, admin, id); err != nil {
		t.Fatal(err)
	}
	link, err := e.m.IssuePasswordLink(e.ctx, admin, id)
	if err != nil || link.Token == "" {
		t.Fatalf("link %+v %v", link, err)
	}
	if err := e.m.AddInvites(e.ctx, admin, id, 2); err != nil {
		t.Fatal(err)
	}
	var codes []string
	rows, err := e.pool.Query(e.ctx, `SELECT code FROM magnetico_web.invites`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		codes = append(codes, c)
	}
	rows.Close()
	if len(codes) != 2 {
		t.Fatalf("%d invitations", len(codes))
	}
	if n, err := e.m.RevokeUnusedInvites(e.ctx, admin, id); err != nil || n != 2 {
		t.Fatalf("revoke unused: %d %v", n, err)
	}
	if _, err := e.m.RevokeAPITokens(e.ctx, admin, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.RevokeRSSTokens(e.ctx, admin, id); err != nil {
		t.Fatal(err)
	}
	if err := e.m.DisableUser(e.ctx, admin, 999999); !errors.Is(err, accounts.ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}

	log := e.log.String()
	for _, action := range []string{"user.disable", "user.enable", "user.password-link", "user.invites-add",
		"user.invites-revoke-unused", "user.api-tokens-revoke", "user.rss-tokens-revoke"} {
		want := "action=" + action + " actor_id=" + strconv.FormatInt(admin.UserID(), 10) + " target=" + strconv.FormatInt(id, 10) + " outcome=ok"
		if !strings.Contains(log, want) {
			t.Errorf("no log line %q in:\n%s", want, log)
		}
	}
	if !strings.Contains(log, "action=user.disable actor_id="+strconv.FormatInt(admin.UserID(), 10)+" target=999999 outcome=failed") {
		t.Errorf("the failure is not logged:\n%s", log)
	}
	for _, secret := range append(codes, link.Token) {
		if strings.Contains(log, secret) {
			t.Fatalf("the log holds a secret:\n%s", log)
		}
	}
}

func TestAnAdministratorCannotDisableTheirOwnAccount(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.user(t, "root")
	if err := e.m.DisableUser(e.ctx, access.Grant(id, "root"), id); !errors.Is(err, ErrSelf) {
		t.Fatalf("%v, want ErrSelf", err)
	}
	if e.count(t, `SELECT count(*) FROM magnetico_web.users WHERE active`) != 1 {
		t.Fatal("the account was disabled")
	}
}

func TestEveryChangeNeedsAPrincipal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	id := e.user(t, "eve")
	var none access.Principal
	for name, f := range map[string]func() error{
		"disable": func() error { return e.m.DisableUser(e.ctx, none, id) },
		"enable":  func() error { return e.m.EnableUser(e.ctx, none, id) },
		"link":    func() error { _, err := e.m.IssuePasswordLink(e.ctx, none, id); return err },
		"invites": func() error { return e.m.AddInvites(e.ctx, none, id, 1) },
		"unused":  func() error { _, err := e.m.RevokeUnusedInvites(e.ctx, none, id); return err },
		"one":     func() error { _, err := e.m.RevokeInvite(e.ctx, none, 1); return err },
		"api":     func() error { _, err := e.m.RevokeAPITokens(e.ctx, none, id); return err },
		"rss":     func() error { _, err := e.m.RevokeRSSTokens(e.ctx, none, id); return err },
	} {
		if err := f(); !errors.Is(err, access.ErrForbidden) {
			t.Errorf("%s: %v, want ErrForbidden", name, err)
		}
	}
	if e.count(t, `SELECT count(*) FROM magnetico_web.invites`) != 0 {
		t.Fatal("something changed")
	}
}
