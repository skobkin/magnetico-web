package persistence

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
)

// How a search is sent must not make it depend on the server's output settings:
// text results of bytea are only readable in the default hex form.
func TestSearchDoesNotDependOnByteaOutput(t *testing.T) {
	e := newReaderEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	e.seed(t, "common needle", 1, 1, 1)
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	cfg.ConnConfig.RuntimeParams["bytea_output"] = "escape"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := NewReader(pool, codec.DefaultLimits())
	for _, spec := range []SearchSpec{
		{Terms: []string{"needle"}, Sort: SortDiscovered, Desc: true, Limit: 5},
		{Terms: []string{"needle"}, Sort: SortSize, Limit: 5},
		{Terms: []string{"needle"}, Sort: SortName, Limit: 5},
		{Sort: SortDiscovered, Desc: true, Limit: 5},
	} {
		page, err := r.SearchTorrents(ctx, spec)
		if err != nil {
			t.Fatalf("sort %d, %d words: %v", spec.Sort, len(spec.Terms), err)
		}
		if len(page.Items) != 1 || len(page.Items[0].InfoHash) != 20 {
			t.Errorf("sort %d, %d words: page = %+v", spec.Sort, len(spec.Terms), page.Items)
		}
	}
}

// Date- and size-ordered word searches are planned for their actual words every
// time. A named prepared statement can turn to a generic plan after a few runs,
// and then which searches are slow depends on what the connection ran before
// (#57).
func TestWordSearchIsNeverPlannedGenerically(t *testing.T) {
	e := newReaderEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	e.seed(t, "common needle", 1, 1, 1)
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := NewReader(pool, codec.DefaultLimits())
	for _, sort := range []SortKey{SortDiscovered, SortSize} {
		page, err := r.SearchTorrents(ctx, SearchSpec{Terms: []string{"needle"}, Sort: sort, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].Name != "common needle" {
			t.Fatalf("sort %d: page = %+v", sort, page.Items)
		}
	}
	var cached int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_prepared_statements
	    WHERE statement LIKE 'SELECT id, info_hash, name%ILIKE%'`).Scan(&cached); err != nil {
		t.Fatal(err)
	}
	if cached != 0 {
		t.Errorf("%d word searches are kept as prepared statements, want none", cached)
	}
}
