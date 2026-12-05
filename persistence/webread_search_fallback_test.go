package persistence

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	pool := searchPool(t, e.dsn, func(cfg *pgxpool.Config) {
		cfg.MaxConns = 1
		cfg.ConnConfig.Tracer = rec
		// The test table is small enough for the planner to choose the trigram
		// index by itself; without bitmap scans the first form has to walk.
		cfg.ConnConfig.RuntimeParams["enable_bitmapscan"] = "off"
	})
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
	// The budget is generous because that time also bounds the one statement.
	r.walkBudget = 30 * time.Second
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

// The walk budget is the operator's: a value is what the walk runs under, and
// zero turns the second run off. A search then runs once, still planned for its
// words each time.
func TestSearchWalkBudgetOption(t *testing.T) {
	e := newReaderEnv(t)
	e.seed(t, "needle", 1, 1, 1)
	rec := &sqlRecorder{}
	pool := searchPool(t, e.dsn, func(cfg *pgxpool.Config) { cfg.ConnConfig.Tracer = rec })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	for _, tt := range []struct {
		name   string
		budget time.Duration
		walk   string // the walk's statement_timeout, "" for no walk
	}{
		{"set", 2 * time.Second, "2000"},
		{"whole milliseconds", 2500*time.Millisecond + 700*time.Microsecond, "2500"},
		{"off", 0, ""},
		// PostgreSQL reads a statement_timeout of 0 as no limit at all.
		{"below a millisecond", 700 * time.Microsecond, ""},
		{"negative", -time.Second, ""},
	} {
		rec.reset()
		r := NewReader(pool, codec.DefaultLimits(), WithSearchWalkBudget(tt.budget))
		page, err := r.SearchTorrents(ctx, SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Limit: 5})
		if err != nil || len(page.Items) != 1 {
			t.Fatalf("%s: %d items, %v", tt.name, len(page.Items), err)
		}
		savepoint := slices.ContainsFunc(rec.sqls, func(s string) bool { return strings.HasPrefix(s, "savepoint") })
		walk := slices.Contains(rec.sqls, "SET LOCAL statement_timeout = "+tt.walk)
		if savepoint != (tt.walk != "") || (tt.walk != "" && !walk) {
			t.Errorf("%s: statements %v, want the walk under %q", tt.name, rec.sqls, tt.walk)
		}
		sqls, args := rec.payload()
		if len(sqls) != 1 || len(args[0]) == 0 || args[0][0] != pgx.QueryExecModeDescribeExec {
			t.Errorf("%s: %d data statements, args %v, want one planned for its words", tt.name, len(sqls), args)
		}
	}
}

// A request whose time runs out between the walk and the second statement
// reports a spent budget, not a storage failure.
func TestSearchBudgetSpentByTheWalkIsNotAStorageError(t *testing.T) {
	e := newReaderEnv(t)
	rec := &sqlRecorder{}
	pool := searchPool(t, e.dsn, func(cfg *pgxpool.Config) { cfg.ConnConfig.Tracer = rec })
	r := NewReader(pool, codec.DefaultLimits())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	// Once the walk is rolled back, the reader's clock leaves no room for
	// another statement.
	r.now = func() time.Time {
		if slices.ContainsFunc(rec.sqls, isSavepointRollback) {
			return deadline.Add(-100 * time.Millisecond)
		}
		return time.Now()
	}
	lockTorrents(t, e.dsn) // so the walk runs into its budget

	_, err := r.SearchTorrents(ctx, SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Limit: 5})
	if !errors.Is(err, ErrBudgetExhausted) || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStorageIO) {
		t.Fatalf("err = %v, want a spent budget that is not a storage error", err)
	}
}

// A connection lost at the walk's rollback is a storage failure, although the
// walk itself had been cut off by its budget.
func TestSearchFailedSavepointRollbackIsAStorageError(t *testing.T) {
	e := newReaderEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	killer := &killOnSavepointRollback{t: t, admin: admin}
	pool := searchPool(t, e.dsn, func(cfg *pgxpool.Config) { cfg.ConnConfig.Tracer = killer })
	lockTorrents(t, e.dsn) // so the walk runs into its budget

	_, err = NewReader(pool, codec.DefaultLimits()).SearchTorrents(ctx,
		SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Limit: 5})
	if killer.killed != 1 {
		t.Fatalf("%d connections ended, want the walk's (err = %v)", killer.killed, err)
	}
	if !errors.Is(err, ErrStorageIO) || errors.Is(err, ErrStatementTimeout) {
		t.Fatalf("err = %v, want a storage error that is not a statement timeout", err)
	}
}

// Someone else's cancellation carries the SQLSTATE of a statement timeout, but
// only the walk's own timeout is a reason to search again: an operator who
// cancels the statement must not see it restarted, however long it has taken
// and whatever language the server speaks.
func TestSearchDoesNotRetryAnExternallyCancelledWalk(t *testing.T) {
	for _, messages := range []struct {
		name        string
		translate   func(string) string
		userRequest string
	}{
		{"the server's messages", func(m string) string { return m }, ""},
		{"translated messages", german, germanUserRequest},
	} {
		t.Run(messages.name+", before the budget", func(t *testing.T) {
			testExternallyCancelledWalk(t, messages.translate, messages.userRequest, 10*time.Second, 0)
		})
		// The time the caller measures can pass the budget while the server's
		// timer, which starts when the statement arrives, has not: here it is
		// sent late.
		t.Run(messages.name+", after the measured duration passed the budget", func(t *testing.T) {
			testExternallyCancelledWalk(t, messages.translate, messages.userRequest, 2*time.Second, 2100*time.Millisecond)
		})
	}
}

// testExternallyCancelledWalk cancels a walk with pg_cancel_backend. The walk
// is sent to the server after sendDelay and runs under budget there.
// userRequest, when set, is what the server must be heard to say.
func testExternallyCancelledWalk(t *testing.T, translate func(string) string, userRequest string, budget, sendDelay time.Duration) {
	e := newReaderEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	rec := &sqlRecorder{}
	tracer := &delayedSearch{sqlRecorder: rec, delay: sendDelay}
	pool := searchPool(t, e.dsn, func(cfg *pgxpool.Config) {
		translated(translate)(cfg)
		cfg.ConnConfig.Tracer = tracer
	})
	timeoutMessage, ok := calibrated(t, pool)
	if !ok {
		t.Fatal("the connection is not calibrated")
	}
	rec.reset()
	tracer.serverError = "" // the calibration's
	r := NewReader(pool, codec.DefaultLimits(), WithSearchWalkBudget(budget))
	lockTorrents(t, e.dsn) // so the walk waits until it is cancelled

	done := make(chan error, 1)
	go func() {
		_, err := r.SearchTorrents(ctx, SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Limit: 5})
		done <- err
	}()
	for cancelled := false; !cancelled; {
		err := admin.QueryRow(ctx, `SELECT count(pg_cancel_backend(pid)) > 0 FROM pg_stat_activity
		    WHERE datname = current_database() AND pid <> pg_backend_pid() AND wait_event_type = 'Lock'`).Scan(&cancelled)
		if err != nil {
			t.Fatalf("cancel the walk: %v", err)
		}
		if !cancelled {
			time.Sleep(10 * time.Millisecond)
		}
	}

	if err := <-done; !errors.Is(err, ErrStatementTimeout) {
		t.Fatalf("err = %v, want the cancelled statement's", err)
	}
	// One data statement: no second run, and no calibration after the fact.
	if sqls, _ := rec.payload(); len(sqls) != 1 {
		t.Errorf("data statements = %q, want the cancelled walk only", sqls)
	}
	// The server's message shows that the cancellation, not its timer, ended
	// the walk.
	if tracer.serverError == "" || tracer.serverError == timeoutMessage || (userRequest != "" && tracer.serverError != userRequest) {
		t.Errorf("the server reported %q, want a user's cancellation", tracer.serverError)
	}
}

// delayedSearch records statements, holds back the first one that reads the
// torrents for delay, and keeps the first message the server answered with.
type delayedSearch struct {
	*sqlRecorder
	delay       time.Duration
	once        sync.Once
	serverError string
}

func (d *delayedSearch) TraceQueryEnd(_ context.Context, _ *pgx.Conn, q pgx.TraceQueryEndData) {
	var pe *pgconn.PgError
	if d.serverError == "" && errors.As(q.Err, &pe) {
		d.serverError = pe.Message
	}
}

func (d *delayedSearch) TraceQueryStart(ctx context.Context, c *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	ctx = d.sqlRecorder.TraceQueryStart(ctx, c, q)
	if strings.Contains(q.SQL, "FROM magneticod.torrents") {
		d.once.Do(func() { time.Sleep(d.delay) })
	}
	return ctx
}

func isSavepointRollback(sql string) bool { return strings.HasPrefix(sql, "rollback to savepoint") }

// killOnSavepointRollback ends the server process of a connection that is
// about to roll back a savepoint.
type killOnSavepointRollback struct {
	t      *testing.T
	admin  *pgx.Conn
	killed int
}

func (k *killOnSavepointRollback) TraceQueryStart(ctx context.Context, c *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if isSavepointRollback(d.SQL) {
		var gone bool
		// Waits until the process has ended, so the rollback cannot reach it.
		if err := k.admin.QueryRow(ctx, `SELECT pg_terminate_backend($1, 10000)`, int32(c.PgConn().PID())).Scan(&gone); err != nil || !gone {
			k.t.Errorf("end the server process: ended=%v, %v", gone, err)
		}
		k.killed++
	}
	return ctx
}

func (k *killOnSavepointRollback) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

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
