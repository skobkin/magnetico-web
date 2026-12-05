package trackers

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/webschema"
	"github.com/skobkin/magnetico-web/persistence"
)

// newEditor returns an Editor over a schema with an empty tracker list.
func newEditor(t *testing.T) (*Editor, *pgxpool.Pool, context.Context) {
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
	if _, err := pool.Exec(ctx, `DELETE FROM magnetico_web.trackers`); err != nil {
		t.Fatal(err)
	}
	return NewEditor(pool), pool, ctx
}

func listed(t *testing.T, ctx context.Context, e *Editor) []string {
	t.Helper()
	list, err := e.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range list {
		out = append(out, strconv.Itoa(x.Position)+" "+x.URL)
	}
	return out
}

func same(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("list = %q, want %q", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("list = %q, want %q", got, want)
		}
	}
}

func TestUpdateChangesURLAndPositionAndForgetsTheOldResult(t *testing.T) {
	t.Parallel()
	e, pool, ctx := newEditor(t)
	const a, b, c = "udp://a.example.org:1/announce", "udp://b.example.org:1/announce", "udp://c.example.org:1/announce"
	var ids []int64
	for _, u := range []string{a, b, c} {
		x, err := e.Add(ctx, u, 0)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, x.ID)
		if _, err := pool.Exec(ctx, `INSERT INTO magnetico_web.tracker_status (tracker_id, checked_at, outcome, attempts, consecutive_failures)
            VALUES ($1, now(), 'ok', 1, 0)`, x.ID); err != nil {
			t.Fatal(err)
		}
	}
	checked := func(id int64) bool {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM magnetico_web.tracker_status WHERE tracker_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == 1
	}
	var created time.Time
	if err := pool.QueryRow(ctx, `SELECT created_at FROM magnetico_web.trackers WHERE id = $1`, ids[2]).Scan(&created); err != nil {
		t.Fatal(err)
	}

	// A position change alone keeps the result.
	if _, err := e.Update(ctx, ids[2], c, 1); err != nil {
		t.Fatal(err)
	}
	same(t, listed(t, ctx, e), "1 "+c, "2 "+a, "3 "+b)
	if !checked(ids[2]) {
		t.Fatal("a move dropped the result")
	}

	// A new URL keeps the id and creation time and drops the old URL's result.
	const d = "https://d.example.org/announce"
	got, err := e.Update(ctx, ids[2], d, 0)
	if err != nil || got.ID != ids[2] || got.Position != 1 || got.URL != d {
		t.Fatalf("Update = %+v, %v", got, err)
	}
	same(t, listed(t, ctx, e), "1 "+d, "2 "+a, "3 "+b)
	if checked(ids[2]) || !checked(ids[0]) {
		t.Fatal("results after a URL change")
	}
	var after time.Time
	if err := pool.QueryRow(ctx, `SELECT created_at FROM magnetico_web.trackers WHERE id = $1`, ids[2]).Scan(&after); err != nil || !after.Equal(created) {
		t.Fatalf("created_at %v -> %v (%v)", created, after, err)
	}

	var refused *RefusedError
	for name, err := range map[string]error{
		"duplicate URL": second(e.Update(ctx, ids[2], a, 0)),
		"position":      second(e.Update(ctx, ids[2], d, 4)),
		"unknown id":    second(e.Update(ctx, 999999, d, 0)),
	} {
		if !errors.As(err, &refused) {
			t.Errorf("%s: %v, want RefusedError", name, err)
		}
	}
	if _, err := e.Update(ctx, ids[2], "ftp://x.example.org/", 0); !errors.Is(err, accounts.ErrInvalid) {
		t.Errorf("bad scheme: %v", err)
	}
	same(t, listed(t, ctx, e), "1 "+d, "2 "+a, "3 "+b)
}

func second[T any](_ T, err error) error { return err }

// The runtime role edits the list with the documented tracker grant and no
// grant on tracker_status beyond what the check already needs.
func TestRuntimeRoleEditsWithoutDeletingResults(t *testing.T) {
	t.Parallel()
	owner, pool, ctx := newEditor(t)
	x, err := owner.Add(ctx, "udp://a.example.org:1/announce", 0)
	if err != nil {
		t.Fatal(err)
	}
	role := "rt_" + pgtest.RandomSuffix()
	q := pgtest.QuoteIdent(role)
	dsn := pool.Config().ConnString()
	for _, s := range []string{
		`CREATE ROLE ` + q + ` LOGIN`,
		`GRANT USAGE ON SCHEMA magnetico_web TO ` + q,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON magnetico_web.trackers TO ` + q,
		`GRANT SELECT, INSERT, UPDATE ON magnetico_web.tracker_status TO ` + q,
		`INSERT INTO magnetico_web.tracker_status (tracker_id, checked_at, outcome, attempts, consecutive_failures)
            VALUES (` + strconv.FormatInt(x.ID, 10) + `, now(), 'ok', 1, 0)`,
	} {
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = role
	rt, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		rt.Close()
		_, _ = pool.Exec(context.Background(), `DROP OWNED BY `+q)
		_, _ = pool.Exec(context.Background(), `DROP ROLE `+q)
	})
	if _, err := NewEditor(rt).Update(ctx, x.ID, "udp://b.example.org:1/announce", 0); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM magnetico_web.tracker_status`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("results left: %d %v", n, err)
	}
}
