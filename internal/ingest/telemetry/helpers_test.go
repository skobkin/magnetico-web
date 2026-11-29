package telemetry

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/persistence"
)

func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

var bg = context.Background()

const crawlerA = "00000000-0000-4000-8000-00000000000a"

type tenv struct {
	t    *testing.T
	dsn  string
	pool *pgxpool.Pool
	s    *Store
	// clock is the database clock of the store's report transactions
	// (nil: clock_timestamp()); at sets it.
	clock *time.Time
}

// newTEnv builds a database with the 0.8.0 and statistics schemas (the
// telemetry migration applied) and a store over it.
func newTEnv(t *testing.T) *tenv {
	t.Helper()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	if err := persistence.InitSchema(bg, dsn); err != nil {
		t.Fatal(err)
	}
	if err := opstats.InitSchema(bg, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(bg, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	e := &tenv{t: t, dsn: dsn, pool: pool, s: newStore(t, dsn)}
	e.s.dbClock = func() *time.Time { return e.clock }
	return e
}

func newStore(t *testing.T, dsn string) *Store {
	t.Helper()
	s, err := New(Options{DSN: dsn, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func (e *tenv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(bg, sql, args...); err != nil {
		e.t.Fatalf("%.120s: %v", sql, err)
	}
}

func (e *tenv) int(sql string, args ...any) int64 {
	e.t.Helper()
	var n *int64
	if err := e.pool.QueryRow(bg, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%.120s: %v", sql, err)
	}
	if n == nil {
		return -1
	}
	return *n
}

func (e *tenv) text(sql string, args ...any) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(bg, sql, args...).Scan(&s); err != nil {
		e.t.Fatalf("%.120s: %v", sql, err)
	}
	return s
}

// at makes the next report of the crawler receive exactly ts and sets the
// database clock to ts: the receipt time is
// GREATEST(clock, last_received_at + 1 µs) (spec §5.1). Later reports
// receive ts + 1 µs, + 2 µs, … with the clock still at ts, as when they
// arrive within a microsecond of each other.
func (e *tenv) at(crawler string, ts time.Time) {
	e.t.Helper()
	e.clock = &ts
	e.exec(`INSERT INTO magnetico_stats.crawler_telemetry_state (crawler_id, last_received_at) VALUES ($1, $2)
ON CONFLICT (crawler_id) DO UPDATE SET last_received_at = EXCLUDED.last_received_at`, crawler, ts.Add(-time.Microsecond))
}

func (e *tenv) submit(crawler string, r *wire.Report) (Result, error) {
	e.t.Helper()
	if err := r.Validate(); err != nil {
		e.t.Fatalf("the test built an invalid report: %v", err)
	}
	return e.s.Submit(bg, crawler, r)
}

func (e *tenv) mustSubmit(crawler string, r *wire.Report, want Result) {
	e.t.Helper()
	got, err := e.submit(crawler, r)
	if err != nil || got != want {
		e.t.Fatalf("seq %d: %q %v, want %q", r.Seq, got, err, want)
	}
}

// future is a fixed receipt time far after the database clock.
var future = time.Date(2099, 3, 4, 10, 0, 0, 0, time.UTC)

// rep builds a valid report: every counter has the value c, the interval is
// 60 s (G = 15 min), and every gauge holds one sample.
func rep(sess wire.SessionID, seq, uptimeMs, c int64) *wire.Report {
	r := &wire.Report{
		V: 1, SessionID: sess, Seq: seq, UptimeMs: uptimeMs, IntervalMs: min(60_000, uptimeMs), SentAt: 1_764_400_000_000,
		Build: wire.Build{Version: "0.8.0", Commit: "63b2585c", Go: "go1.27.4", OS: "linux", Arch: "amd64"},
	}
	if seq == 1 {
		r.IntervalMs = uptimeMs
	}
	for i, k := range wire.Config {
		r.Config[i] = k.Min
	}
	r.Config[wire.ConfigIndex("telemetry_interval_s")] = 60
	for i := range r.Counters {
		r.Counters[i] = c
	}
	for i, g := range wire.Gauges {
		v := int64(5)
		if g.Sampling == wire.AtReport {
			v = 7
		}
		r.Gauges[i] = wire.Gauge{Present: true, Last: v, Min: v, Max: v, Sum: v, N: 1}
	}
	return r
}

func counterSum(e *tenv, table, crawler string) int64 {
	return e.int(`SELECT sum(dht_results) FROM magnetico_stats.`+table+` WHERE crawler_id = $1`, crawler)
}

// latestRow is the whole latest snapshot as text (byte-for-byte comparison).
func (e *tenv) latestRow(crawler string) string {
	e.t.Helper()
	var s string
	err := e.pool.QueryRow(bg, `SELECT t::text FROM magnetico_stats.crawler_telemetry_latest t WHERE crawler_id = $1`, crawler).Scan(&s)
	if err != nil && !strings.Contains(err.Error(), "no rows") {
		e.t.Fatal(err)
	}
	return s
}

func isUnavailable(err error, retry int) bool {
	var un *UnavailableError
	return errors.As(err, &un) && un.RetryAfter == retry
}
