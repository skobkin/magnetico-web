package persistence

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
)

// A date- or size-ordered name search first walks the ordered index under a
// short budget, and when that is not enough runs again in a form no ordered
// index can serve, so the planner uses the trigram index (#57).
func TestSearchFallsBackWhenTheOrderedWalkIsSlow(t *testing.T) {
	e := newReaderEnv(t)
	ctx := context.Background()
	// The only matches are the oldest and smallest rows, behind 200,000 others:
	// an ordered walk newest or largest first filters them all.
	if _, err := e.pool.Exec(ctx, `INSERT INTO magneticod.torrents (info_hash, name, total_size, discovered_on, file_count)
	    SELECT decode(md5(g::text) || substr(md5('x' || g::text), 1, 8), 'hex'),
	           CASE WHEN g <= 3 THEN 'common needle ' || g ELSE 'common hay ' || g END, g, g, 1
	      FROM generate_series(1, 200000) g`); err != nil {
		t.Fatal(err)
	}

	rec := &sqlRecorder{}
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	cfg.ConnConfig.Tracer = rec
	// The test table is small enough for the planner to choose the trigram
	// index by itself; without bitmap scans the first form has to walk.
	cfg.ConnConfig.RuntimeParams["enable_bitmapscan"] = "off"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	r := NewReader(pool, codec.DefaultLimits())
	r.walkBudget = time.Millisecond

	for _, sort := range []SortKey{SortDiscovered, SortSize} {
		rec.reset()
		searchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		page, err := r.SearchTorrents(searchCtx, SearchSpec{Terms: []string{"common", "needle"}, Sort: sort, Desc: true, Limit: 2})
		cancel()
		if err != nil {
			t.Fatalf("sort %d: %v", sort, err)
		}
		var names []string
		for _, item := range page.Items {
			names = append(names, item.Name)
		}
		if want := []string{"common needle 3", "common needle 2"}; !slices.Equal(names, want) || !page.Extra {
			t.Errorf("sort %d: page = %v extra=%v, want %v with more", sort, names, page.Extra, want)
		}

		// The transaction's budget, the walk's, then what is left of the
		// request's: rolling back the savepoint restores the first value, which
		// no longer lies below the remaining time.
		var timeouts []int
		for _, s := range rec.sqls {
			if v, ok := strings.CutPrefix(s, "SET LOCAL statement_timeout = "); ok {
				ms, err := strconv.Atoi(v)
				if err != nil {
					t.Fatal(err)
				}
				timeouts = append(timeouts, ms)
			}
		}
		if len(timeouts) != 3 || timeouts[1] != 1 || timeouts[2] >= timeouts[0] {
			t.Errorf("sort %d: statement timeouts %v, want the budget, 1, then less than the first", sort, timeouts)
		}

		sqls, args := rec.payload()
		if len(sqls) != 2 {
			t.Fatalf("sort %d: %d data statements, want the walk and its fallback:\n%s", sort, len(sqls), strings.Join(sqls, "\n---\n"))
		}
		fallback := strings.ToLower(sqls[1])
		if !strings.Contains(fallback, "+ 0 desc") {
			t.Errorf("sort %d: the fallback can still use an ordered index:\n%s", sort, sqls[1])
		}
		for _, bad := range []string{"count(", "offset", "union", "info_hash ="} {
			if strings.Contains(fallback, bad) {
				t.Errorf("sort %d: the fallback contains %q", sort, bad)
			}
		}
		if last := args[1][len(args[1])-1]; last != int64(3) {
			t.Errorf("sort %d: LIMIT argument %v, want 3", sort, last)
		}
	}

	// The sort by name has no ordered index to walk, and an empty query has
	// nothing to filter: both run once, whatever the budget.
	for _, spec := range []SearchSpec{
		{Terms: []string{"needle"}, Sort: SortName, Limit: 5},
		{Sort: SortDiscovered, Desc: true, Limit: 5},
	} {
		rec.reset()
		if _, err := r.SearchTorrents(ctx, spec); err != nil {
			t.Fatal(err)
		}
		if sqls, _ := rec.payload(); len(sqls) != 1 {
			t.Errorf("sort %d, %d words: %d data statements, want 1", spec.Sort, len(spec.Terms), len(sqls))
		}
	}

	// A request without room for the walk and a second statement runs once.
	r.walkBudget = time.Hour
	rec.reset()
	searchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err := r.SearchTorrents(searchCtx, SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	if sqls, _ := rec.payload(); len(sqls) != 1 {
		t.Errorf("no room for a fallback: %d data statements, want 1", len(sqls))
	}

	// Time for the walk is not enough by itself: after it, a second statement
	// must still be able to start. The reader's clock reports the budget plus
	// 130 ms as left, so the walk would fit and a statement after it would not.
	r.walkBudget = time.Second
	deadline, _ := searchCtx.Deadline()
	r.now = func() time.Time { return deadline.Add(-r.walkBudget - 130*time.Millisecond) }
	rec.reset()
	if _, err := r.SearchTorrents(searchCtx, SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	for _, s := range rec.sqls {
		if strings.HasPrefix(strings.ToUpper(s), "SAVEPOINT") {
			t.Errorf("a request without room for a second statement still walks under the budget: %v", rec.sqls)
			break
		}
	}
}

// The fallback must be able to use the trigram index and nothing ordered: if it
// could walk idx_torrents_discovered_on or idx_torrents_total_size, a rare pair
// would be as slow the second time (#57). Sequential scans are switched off so
// the small test table does not hide the choice.
func TestSearchFallbackPlanUsesTheTrigramIndex(t *testing.T) {
	e := newReaderEnv(t)
	ctx := context.Background()
	for i := range 20 {
		e.seed(t, fmt.Sprintf("common needle %d", i), int64(i+1), int64(i+1), 1)
	}
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	for _, sort := range []SortKey{SortDiscovered, SortSize} {
		for _, after := range []*Anchor{nil, {ID: 10, Int: 10}} {
			sql, args, err := buildSearchSQL(SearchSpec{
				Terms: []string{"common", "needle"}, Sort: sort, Desc: true, Limit: 5, After: after,
			}, searchUnordered)
			if err != nil {
				t.Fatal(err)
			}
			var plan string
			if err := tx.QueryRow(ctx, "EXPLAIN (FORMAT JSON) "+sql, args...).Scan(&plan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, "idx_torrents_name_gin_trgm") {
				t.Errorf("sort %d, anchor %v: no trigram index in the plan:\n%s", sort, after != nil, plan)
			}
			for _, ordered := range []string{"idx_torrents_discovered_on", "idx_torrents_total_size", "torrents_pkey"} {
				if strings.Contains(plan, ordered) {
					t.Errorf("sort %d, anchor %v: the plan uses %s:\n%s", sort, after != nil, ordered, plan)
				}
			}
		}
	}
}
