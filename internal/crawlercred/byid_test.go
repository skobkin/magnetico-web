package crawlercred

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
)

// The web administrator section names a crawler by id.
func TestOperationsByID(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	c, err := e.st.Add(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetEnabledByID(ctx, c.ID, false); err != nil {
		t.Fatal(err)
	}
	r, err := e.st.RotateTokenByID(ctx, c.ID)
	if err != nil || r.ID != c.ID || r.Name != "alpha" || r.Token == c.Token {
		t.Fatalf("rotate = %+v, %v", r, err)
	}
	rec, err := e.st.LookupDigest(ctx, Digest(r.Token))
	if err != nil || rec.Enabled {
		t.Fatalf("after disable and rotate: %+v %v (a disabled crawler stays disabled)", rec, err)
	}
	if _, err := e.st.LookupDigest(ctx, Digest(c.Token)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old token: %v", err)
	}
	if err := e.st.SetEnabledByID(ctx, c.ID, true); err != nil {
		t.Fatal(err)
	}
	const unknown = "00000000-0000-4000-8000-000000000000"
	if err := e.st.SetEnabledByID(ctx, unknown, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("enable unknown: %v", err)
	}
	if _, err := e.st.RotateTokenByID(ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("rotate unknown: %v", err)
	}
}

// With the documented column grants a restricted web role can add, rotate and
// disable, and still cannot read a credential digest.
func TestRestrictedRoleManagesWithoutReadingDigests(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	role := "web_" + pgtest.RandomSuffix()
	q := pgtest.QuoteIdent(role)
	for _, s := range []string{
		`CREATE ROLE ` + q + ` LOGIN`,
		`GRANT USAGE ON SCHEMA magnetico_ingest TO ` + q,
		`GRANT SELECT (crawler_id, name, enabled, created_at, token_rotated_at, disabled_at) ON magnetico_ingest.crawlers TO ` + q,
		`GRANT INSERT (crawler_id, name, token_hash), UPDATE (token_hash, token_rotated_at, enabled, disabled_at) ON magnetico_ingest.crawlers TO ` + q,
	} {
		if _, err := e.pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	t.Cleanup(func() {
		c, err := pgx.Connect(ctx, e.dsn)
		if err == nil {
			defer c.Close(ctx)
			_, _ = c.Exec(ctx, `DROP OWNED BY `+q)
			_, _ = c.Exec(ctx, `DROP ROLE `+q)
		}
	})
	cfg, err := pgx.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.User = role
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)

	st := New(conn)
	c, err := st.Add(ctx, "alpha")
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if _, err := st.RotateTokenByID(ctx, c.ID); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if err := st.SetEnabledByID(ctx, c.ID, false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	if _, err := conn.Exec(ctx, `SELECT token_hash FROM magnetico_ingest.crawlers`); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("reading digests: %v, want permission denied", err)
	}
}
