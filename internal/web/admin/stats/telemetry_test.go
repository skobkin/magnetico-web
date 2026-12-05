package stats

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/crawlercred"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/telemetry"
)

func TestTelemetryFreshnessPrecedence(t *testing.T) {
	l := func(age time.Duration, ended bool) *TelemetryLatest {
		return &TelemetryLatest{Age: age, Ended: ended, IntervalS: 60}
	}
	for _, tc := range []struct {
		l    *TelemetryLatest
		want TelemetryState
	}{
		{nil, TelemetryNone},
		{l(time.Hour, true), TelemetryStopped}, // stopped wins over every age
		{l(time.Second, true), TelemetryStopped},
		{l(150*time.Second, false), TelemetryReporting}, // 2 × 60 s + 30 s
		{l(151*time.Second, false), TelemetryStale},
		{l(15*time.Minute, false), TelemetryStale},
		{l(15*time.Minute+time.Second, false), TelemetryNotReporting},
	} {
		if got := ClassifyTelemetry(tc.l); got != tc.want {
			t.Errorf("%+v: %v, want %v", tc.l, got, tc.want)
		}
	}
}

// telEnv: statistics and ingest schemas, one registered crawler.
func telEnv(t *testing.T) (*env, string) {
	e := newEnv(t, flags{stats: true, ingest: true})
	c, err := crawlercred.New(e.pool).Add(bg, "tele")
	if err != nil {
		t.Fatal(err)
	}
	return e, c.ID
}

// row inserts a time-series row; cols overrides "col=value" pairs.
func (e *env) telRow(table, crawler string, bucket time.Time, cols string) {
	e.t.Helper()
	vals := map[string]string{"counter_ms": "60000", "reports": "1", "sessions_started": "0", "gap_reports": "0", "multi_session": "false", "saturated": "0"}
	order := []string{"counter_ms", "reports", "sessions_started", "gap_reports", "multi_session", "saturated"}
	for _, c := range telemetry.Counters {
		vals[c.Key] = "0"
		order = append(order, c.Key)
	}
	for _, kv := range strings.Split(cols, ",") {
		if kv == "" {
			continue
		}
		k, v, _ := strings.Cut(kv, "=")
		if _, ok := vals[k]; !ok {
			order = append(order, k)
		}
		vals[k] = v
	}
	var vs []string
	for _, k := range order {
		vs = append(vs, vals[k])
	}
	e.exec(`INSERT INTO magnetico_stats.`+table+` (crawler_id, bucket_start, session_id, `+strings.Join(order, ", ")+`)
VALUES ($1, $2, gen_random_uuid(), `+strings.Join(vs, ", ")+`)`, crawler, bucket)
}

func (e *env) telLatest(crawler string, age time.Duration, ended bool) {
	e.t.Helper()
	cols := []string{"crawler_id", "last_report_at", "session_id", "seq", "session_started_at", "uptime_ms", "clock_skew_ms", "ended",
		"build_version", "build_commit", "build_go", "build_os", "build_arch"}
	vals := []string{"$1", "now() - $2::interval", "gen_random_uuid()", "7", "now() - interval '1 hour'", "3600000", "-9000", "$3",
		"'0.8.0'", "'63b2585c'", "'go1.27.4'", "'linux'", "'amd64'"}
	for _, c := range telemetry.Config {
		cols = append(cols, opstats.TelemetryConfigColumn(c.Key))
		switch c.Key {
		case "telemetry_interval_s":
			vals = append(vals, "60")
		case "leech_max_active":
			vals = append(vals, "32")
		case "queue_max_bytes":
			vals = append(vals, "1000")
		default:
			if c.Kind == telemetry.ConfigBool {
				vals = append(vals, "false")
			} else {
				vals = append(vals, fmt.Sprint(c.Min))
			}
		}
	}
	cols = append(cols, "leech_active_last")
	vals = append(vals, "16")
	e.exec(`INSERT INTO magnetico_stats.crawler_telemetry_latest (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(vals, ", ")+`)`,
		crawler, fmt.Sprintf("%d seconds", int(age.Seconds())), ended)
}

func ptrv(p *float64) string {
	if p == nil {
		return "nil"
	}
	return fmt.Sprint(*p)
}

func line(s TelemetrySeries, key string) TelemetryLine {
	for _, l := range s.Lines {
		if l.Key == key {
			return l
		}
	}
	return TelemetryLine{}
}

// Gaps are not zeros; a multi-session bucket keeps its counts and suppresses
// rates and gauges; notes mark open, gap-spanning, multi-session, sparse and
// saturated buckets.
func TestTelemetrySeriesGapsSuppressionAndNotes(t *testing.T) {
	e, id := telEnv(t)
	now := time.Now().UTC().Truncate(time.Minute)
	e.clk.t = now.Add(30 * time.Second)
	e.telLatest(id, 30*time.Second, false)
	m := func(back int) time.Time { return now.Add(-time.Duration(back) * time.Minute) }
	e.telRow(opstats.TelemetryMinute, id, m(10), "retrieval_succeeded=120,leech_active_min=10,leech_active_max=20,leech_active_sum=900,leech_active_n=60")
	e.telRow(opstats.TelemetryMinute, id, m(8), "retrieval_succeeded=50,multi_session=true,leech_active_min=1,leech_active_max=2,leech_active_sum=90,leech_active_n=60")
	e.telRow(opstats.TelemetryMinute, id, m(5), "counter_ms=300000,gap_reports=1,retrieval_succeeded=600,saturated=1,leech_active_min=1,leech_active_max=1,leech_active_sum=10,leech_active_n=10")
	e.telRow(opstats.TelemetryMinute, id, m(3), "sessions_started=1,retrieval_succeeded=10,leech_active_min=1,leech_active_max=1,leech_active_sum=60,leech_active_n=60")
	s, _, err := e.svc.TelemetrySeries(bg, admin, TelemetryQuery{CrawlerID: id, Group: "retrieval", Range: RangeHour})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Buckets) != 60 || !s.Buckets[59].Equal(now) || s.Resolution != "minute" {
		t.Fatalf("buckets %d, last %v", len(s.Buckets), s.Buckets[len(s.Buckets)-1])
	}
	idx := func(ts time.Time) int { return int(ts.Sub(s.Buckets[0]) / time.Minute) }
	succ, act := line(s, "retrieval_succeeded"), line(s, "leech_active")
	if v := succ.Values[idx(m(10))]; v == nil || *v != 2 {
		t.Fatalf("rate %s, want 120 / 60 s = 2", ptrv(v))
	}
	if succ.Values[idx(m(9))] != nil || succ.Counts[idx(m(9))] != nil || act.Values[idx(m(9))] != nil {
		t.Fatal("a missing bucket is not a gap")
	}
	if succ.Values[idx(m(8))] != nil || act.Values[idx(m(8))] != nil || succ.Counts[idx(m(8))] == nil || *succ.Counts[idx(m(8))] != 50 {
		t.Fatal("a multi-session bucket must keep its count and suppress the rate and the gauge")
	}
	if v := succ.Values[idx(m(5))]; v == nil || *v != 2 { // 600 over 300 s: over the observed interval
		t.Fatalf("gap-spanning rate %s", ptrv(v))
	}
	if v := act.Values[idx(m(10))]; v == nil || *v != 15 || *act.Min[idx(m(10))] != 10 || *act.Max[idx(m(10))] != 20 {
		t.Fatalf("gauge mean %s", ptrv(v))
	}
	if v := line(s, "saturation").Values[idx(m(10))]; v == nil || *v != 15.0/32 {
		t.Fatalf("saturation %s against the current limit 32", ptrv(v))
	}
	notes := func(ts time.Time) string { return strings.Join(s.Notes[idx(ts)], ",") }
	if notes(m(8)) != "multiple_sessions" || notes(m(5)) != "spans_gap,sparse_samples,saturated" || notes(m(10)) != "" || notes(now) != "open" || !s.Open[59] {
		t.Fatalf("notes: %q %q %q %q", notes(m(8)), notes(m(5)), notes(m(10)), notes(now))
	}
	if notes(m(3)) != "session_started" {
		t.Fatalf("a bucket in which a session started has the notes %q", notes(m(3)))
	}
	if s.Next != "" || s.Previous == "" {
		t.Fatalf("navigation %q %q", s.Previous, s.Next)
	}
	// The previous hour is not open and offers a next one.
	p, _, err := e.svc.TelemetrySeries(bg, admin, TelemetryQuery{CrawlerID: id, Group: "retrieval", Range: RangeHour, End: s.Previous})
	if err != nil || p.Open[59] || p.Next == "" {
		t.Fatalf("previous: %v %v %q", err, p.Open[59], p.Next)
	}
}

func TestTelemetryQueryValidation(t *testing.T) {
	e, id := telEnv(t)
	now := time.Now().UTC().Truncate(time.Hour)
	e.clk.t = now.Add(10 * time.Minute)
	for _, tc := range []struct {
		q   TelemetryQuery
		err error
	}{
		{TelemetryQuery{CrawlerID: id, Group: "bogus", Range: RangeDay}, ErrBadQuery},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: "fortnight"}, ErrBadQuery},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeHour, End: "yesterday"}, ErrBadQuery},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeHour, End: now.Add(30 * time.Second).Format(time.RFC3339)}, ErrBadQuery},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeWeek, End: now.Add(time.Minute).Format(time.RFC3339)}, ErrBadQuery},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeHour, End: now.Add(31 * 24 * -time.Hour).Format(time.RFC3339)}, ErrPeriodOutOfRange},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeHour, End: now.Add(3 * time.Hour).Format(time.RFC3339)}, ErrPeriodOutOfRange},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeYear, End: "2010-01-01T00:00:00Z"}, ErrPeriodOutOfRange},
		{TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeYear, End: now.Add(-5 * 365 * 24 * time.Hour).Format(time.RFC3339)}, nil},
		{TelemetryQuery{CrawlerID: id, Group: "runtime", Range: RangeWeek}, nil},
	} {
		if _, _, err := e.svc.TelemetrySeries(bg, admin, tc.q); !errors.Is(err, tc.err) {
			t.Errorf("%+v: %v, want %v", tc.q, err, tc.err)
		}
	}
	for r, want := range map[string]int{RangeHour: 60, RangeDay: 1440, RangeWeek: 2016, RangeMonth: 720, RangeYear: 8760} {
		s, _, err := e.svc.TelemetrySeries(bg, admin, TelemetryQuery{CrawlerID: id, Group: "dht", Range: r})
		if err != nil || len(s.Buckets) != want {
			t.Errorf("%s: %d buckets, %v", r, len(s.Buckets), err)
		}
	}
}

func TestCrawlerDetail(t *testing.T) {
	e, id := telEnv(t)
	if _, _, err := e.svc.Crawler(bg, admin, "00000000-0000-4000-8000-0000000000ff"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown crawler: %v", err)
	}
	d, _, err := e.svc.Crawler(bg, admin, id)
	if err != nil || d.Crawler == nil || d.Telemetry.State != TelemetryNone {
		t.Fatalf("no telemetry yet: %+v %v", d.Telemetry, err)
	}
	e2, id2 := telEnv(t)
	now := time.Now().UTC().Truncate(time.Minute)
	e2.telLatest(id2, 20*time.Second, false)
	e2.exec(`INSERT INTO magnetico_stats.crawler_telemetry_state (crawler_id, reports_stored, reports_duplicate) VALUES ($1, 41, 2)`, id2)
	e2.telRow(opstats.TelemetryMinute, id2, now.Add(-2*time.Minute), "dht_results=600")
	e2.telRow(opstats.TelemetryMinute, id2, now.Add(-time.Minute), "dht_results=999,multi_session=true")
	d, _, err = e2.svc.Crawler(bg, admin, id2)
	if err != nil {
		t.Fatal(err)
	}
	tl := d.Telemetry
	if tl.State != TelemetryReporting || tl.Latest == nil || tl.Latest.Build.Version != "0.8.0" || tl.Latest.ClockSkewMs != -9000 ||
		tl.Receipt.Counts["reports_stored"] != 41 || !tl.MultiSession24h {
		t.Fatalf("%+v", tl)
	}
	if !tl.RatesAt.Equal(now.Add(-2*time.Minute)) || tl.Rates[telemetry.CounterIndex("dht_results")].Value != 10 {
		t.Fatalf("current rates from %v: the newest bucket that is not suppressed", tl.RatesAt)
	}
	// Aged in the cache: the state follows the age.
	e2.clk.t = e2.clk.t.Add(5 * time.Second)
	if d, _, _ = e2.svc.Crawler(bg, admin, id2); d.Telemetry.Latest.Age < 25*time.Second {
		t.Fatalf("age %v", d.Telemetry.Latest.Age)
	}
	// A stopped crawler stays stopped however old its report.
	e3, id3 := telEnv(t)
	e3.telLatest(id3, 48*time.Hour, true)
	if d, _, _ := e3.svc.Crawler(bg, admin, id3); d.Telemetry.State != TelemetryStopped {
		t.Fatalf("stopped: %v", d.Telemetry.State)
	}
}

func TestCrawlerListCarriesTelemetryAndVersion(t *testing.T) {
	e, id := telEnv(t)
	if _, err := crawlercred.New(e.pool).Add(bg, "silent"); err != nil {
		t.Fatal(err)
	}
	e.telLatest(id, 10*time.Minute, false)
	pg, _, err := e.svc.Crawlers(bg, admin, Cursor{})
	if err != nil || !pg.TelemetryAvailable || len(pg.Items) != 2 {
		t.Fatalf("%+v %v", pg, err)
	}
	for _, c := range pg.Items {
		switch c.Name {
		case "tele":
			if c.Telemetry == nil || c.Telemetry.State != TelemetryStale || c.Telemetry.Version != "0.8.0" {
				t.Fatalf("tele: %+v", c.Telemetry)
			}
		case "silent":
			if c.Telemetry != nil {
				t.Fatal("a crawler without telemetry has a summary")
			}
		}
	}
}

// Degradation: a web role without SELECT on the telemetry tables shows
// telemetry as unavailable (naming the grant) while the statistics stay up;
// a pending schema makes the whole section pending (#73).
func TestTelemetryDegradation(t *testing.T) {
	e, id := telEnv(t)
	role := "web_" + pgtest.RandomSuffix()
	e.exec(`CREATE ROLE ` + pgtest.QuoteIdent(role) + ` LOGIN`)
	t.Cleanup(func() {
		e.exec(`DROP OWNED BY ` + pgtest.QuoteIdent(role))
		e.exec(`DROP ROLE ` + pgtest.QuoteIdent(role))
	})
	var stats []string
	for _, n := range opstats.GroupTableNames(opstats.GroupStatistics) {
		stats = append(stats, "magnetico_stats."+n)
	}
	e.exec(`GRANT USAGE ON SCHEMA magnetico_stats, magnetico_ingest TO ` + pgtest.QuoteIdent(role))
	e.exec(`GRANT SELECT ON magnetico_stats.schema_migrations, ` + strings.Join(stats, ", ") + ` TO ` + pgtest.QuoteIdent(role))
	e.exec(`GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_ingest TO ` + pgtest.QuoteIdent(role))
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = role
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	svc := NewService(pool)
	d, _, err := svc.Crawler(bg, admin, id)
	if err != nil || d.Telemetry.State != TelemetryUnavailable || !strings.Contains(d.Telemetry.Problem, "crawler_telemetry") {
		t.Fatalf("missing grant: %+v %v", d.Telemetry, err)
	}
	if o, _, err := svc.Overview(bg, admin); err != nil || o.Schema != StateUp {
		t.Fatalf("the statistics must stay up: %v %v", o.Schema, err)
	}
	if pg, _, err := svc.Crawlers(bg, admin, Cursor{}); err != nil || pg.TelemetryAvailable || !pg.StatsAvailable {
		t.Fatalf("list: %+v %v", pg, err)
	}
	// Pending telemetry migration: the whole statistics section is pending.
	e.exec(`DELETE FROM magnetico_stats.schema_migrations WHERE id LIKE '%__add_crawler_telemetry'`)
	for _, n := range opstats.GroupTableNames(opstats.GroupTelemetry) {
		e.exec(`DROP TABLE magnetico_stats.` + n)
	}
	e.clk.t = e.clk.t.Add(time.Minute)
	d, _, err = e.svc.Crawler(bg, admin, id)
	if err != nil || d.Telemetry.State != TelemetryUnavailable || !strings.Contains(d.Telemetry.Problem, "being upgraded") {
		t.Fatalf("pending: %+v %v", d.Telemetry, err)
	}
	if o, _, _ := e.svc.Overview(bg, admin); o.Schema != StatePending {
		t.Fatalf("overview: %v", o.Schema)
	}
}

// Every stored value converts without overflow (review of #72).
func TestTelemetryNumericBoundaries(t *testing.T) {
	for _, tc := range []struct {
		f    float64
		want time.Duration
	}{
		{0, 0}, {1.5, 1500 * time.Millisecond}, {-5, -5 * time.Second}, {8.9e9, time.Duration(8.9e9) * time.Second},
		{9e9, maxAge}, {1e300, maxAge}, {math.Inf(1), maxAge}, {-1e300, -maxAge}, {math.NaN(), 0},
	} {
		if got := ageSeconds(tc.f); got != tc.want {
			t.Errorf("ageSeconds(%v) = %v, want %v", tc.f, got, tc.want)
		}
	}
	if got := addAge(maxAge-time.Second, time.Hour); got != maxAge {
		t.Errorf("addAge saturates: %v", got)
	}
	if got := addAge(time.Minute, time.Second); got != time.Minute+time.Second {
		t.Errorf("addAge: %v", got)
	}
	// The interval is clamped to its accepted range before the arithmetic.
	for _, tc := range []struct {
		interval int64
		age      time.Duration
		want     TelemetryState
	}{
		{math.MaxInt64, 1830 * time.Second, TelemetryReporting}, // as 900 s: 2 × 900 + 30 = 1830 s
		{math.MaxInt64, 1831 * time.Second, TelemetryNotReporting},
		{telemetry.Cap, 10 * time.Second, TelemetryReporting},
		{math.MinInt64, 60 * time.Second, TelemetryReporting}, // as 15 s: 60 s
		{math.MinInt64, 61 * time.Second, TelemetryStale},
		{900, maxAge, TelemetryNotReporting},
		{900, -maxAge, TelemetryReporting},
	} {
		if got := ClassifyTelemetry(&TelemetryLatest{Age: tc.age, IntervalS: tc.interval}); got != tc.want {
			t.Errorf("interval %d, age %v: %v, want %v", tc.interval, tc.age, got, tc.want)
		}
	}
}

// webRolePool is a pool of a new login role with the given grants ($ROLE).
func (e *env) webRolePool(grants ...string) *pgxpool.Pool {
	e.t.Helper()
	role := "web_" + pgtest.RandomSuffix()
	e.exec(`CREATE ROLE ` + pgtest.QuoteIdent(role) + ` LOGIN`)
	e.t.Cleanup(func() {
		e.exec(`DROP OWNED BY ` + pgtest.QuoteIdent(role))
		e.exec(`DROP ROLE ` + pgtest.QuoteIdent(role))
	})
	for _, g := range grants {
		e.exec(strings.ReplaceAll(g, "$ROLE", pgtest.QuoteIdent(role)))
	}
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		e.t.Fatal(err)
	}
	cfg.ConnConfig.User = role
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(pool.Close)
	return pool
}

// lockTables holds ACCESS EXCLUSIVE locks on tables until the test ends.
func (e *env) lockTables(tables ...string) {
	e.t.Helper()
	tx, err := e.pool.Begin(bg)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = tx.Rollback(bg) })
	for _, n := range tables {
		if _, err := tx.Exec(bg, `LOCK TABLE magnetico_stats.`+n+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			e.t.Fatal(err)
		}
	}
}

// telemetryProbe records that a telemetry table was queried while the query's
// context was still live.
type telemetryProbe struct {
	opstats.DB
	reached *atomic.Bool
}

func (p telemetryProbe) note(ctx context.Context, sql string) {
	if ctx.Err() == nil && strings.Contains(sql, "magnetico_stats.crawler_telemetry") {
		p.reached.Store(true)
	}
}

func (p telemetryProbe) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.note(ctx, sql)
	return p.DB.Query(ctx, sql, args...)
}

func (p telemetryProbe) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	p.note(ctx, sql)
	return p.DB.QueryRow(ctx, sql, args...)
}

// Degradation isolation, both directions (review of #72): telemetry tables
// that do not answer leave the registry, the activity and the page intact;
// statistics tables that do not answer, or a web role without grants on
// them, leave readable telemetry readable.
func TestTelemetryDegradationIsolation(t *testing.T) {
	setup := func(t *testing.T) (*env, string) {
		e, id := telEnv(t)
		e.exec(`INSERT INTO magnetico_stats.crawler_activity (crawler_id, first_seen_at, last_seen_at, last_ip, records_received)
VALUES ($1, now() - interval '1 day', now() - interval '1 minute', '192.0.2.1', 5)`, id)
		e.telLatest(id, 20*time.Second, false)
		return e, id
	}
	bounded := func(t *testing.T, what string, f func()) {
		t.Helper()
		begin := time.Now()
		f()
		if took := time.Since(begin); took > TelemetryReadTimeout+ActivityReadTimeout+time.Second {
			t.Errorf("%s took %v", what, took)
		}
	}

	t.Run("telemetry tables locked", func(t *testing.T) {
		e, id := setup(t)
		e.lockTables(opstats.GroupTableNames(opstats.GroupTelemetry)...)
		bounded(t, "the crawler page", func() {
			d, _, err := e.svc.Crawler(bg, admin, id)
			if err != nil || d.Crawler == nil || !d.StatsAvailable || d.Crawler.Activity == nil || d.Crawler.Activity.Received != 5 {
				t.Fatalf("registry and activity: %+v %v", d, err)
			}
			if d.Telemetry.State != TelemetryUnavailable || d.Telemetry.Problem != telemetryReadProblem {
				t.Fatalf("telemetry: %+v", d.Telemetry)
			}
		})
		bounded(t, "the crawler list", func() {
			pg, _, err := e.svc.Crawlers(bg, admin, Cursor{})
			if err != nil || pg.TelemetryAvailable || !pg.StatsAvailable || len(pg.Items) != 1 || pg.Items[0].Activity == nil || pg.Items[0].Telemetry != nil {
				t.Fatalf("list: %+v %v", pg, err)
			}
		})
	})

	t.Run("telemetry read cut short by the load budget", func(t *testing.T) {
		// Less than TelemetryReadTimeout of the cache load's own budget is left
		// when the telemetry read starts: the registry and activity already
		// read are kept, and telemetry is unavailable (review of #72).
		e, id := setup(t)
		e.lockTables(opstats.GroupTableNames(opstats.GroupTelemetry)...)
		saved := TelemetryReadTimeout
		t.Cleanup(func() { TelemetryReadTimeout = saved })
		// cut runs read with a load budget below TelemetryReadTimeout. The
		// budget also has to cover the reads before the telemetry one: it
		// starts short and doubles while a slow machine uses it up first.
		cut := func(read func(svc *Service) (ok bool, got string)) {
			t.Helper()
			for budget := saved / 2; ; budget *= 2 {
				TelemetryReadTimeout = 2 * budget
				var reached atomic.Bool
				svc := NewService(telemetryProbe{e.pool, &reached}, WithClock(e.clk.now))
				svc.crawler.loadTimeout, svc.crawlers.loadTimeout = budget, budget
				ok, got := read(svc)
				if !reached.Load() && budget < 8*saved {
					continue
				}
				if !ok || !reached.Load() {
					t.Fatalf("budget %v, telemetry read started in time %v: %s", budget, reached.Load(), got)
				}
				return
			}
		}
		cut(func(svc *Service) (bool, string) {
			d, f, err := svc.Crawler(bg, admin, id)
			ok := err == nil && !f.Stale && d.Crawler != nil && d.Crawler.Activity != nil && d.Telemetry.State == TelemetryUnavailable
			return ok, fmt.Sprintf("page: %+v %+v %v", d, f, err)
		})
		cut(func(svc *Service) (bool, string) {
			pg, f, err := svc.Crawlers(bg, admin, Cursor{})
			ok := err == nil && !f.Stale && !pg.TelemetryAvailable && len(pg.Items) == 1 && pg.Items[0].Activity != nil
			return ok, fmt.Sprintf("list: %+v %+v %v", pg, f, err)
		})
	})

	t.Run("activity table locked", func(t *testing.T) {
		e, id := setup(t)
		e.lockTables("crawler_activity")
		bounded(t, "the crawler page", func() {
			d, _, err := e.svc.Crawler(bg, admin, id)
			if err != nil || d.Crawler == nil || d.StatsAvailable || d.Crawler.Activity != nil {
				t.Fatalf("registry without activity: %+v %v", d, err)
			}
			if d.Telemetry.State != TelemetryReporting || d.Telemetry.Latest == nil {
				t.Fatalf("telemetry: %+v", d.Telemetry)
			}
		})
		bounded(t, "the crawler list", func() {
			pg, _, err := e.svc.Crawlers(bg, admin, Cursor{})
			if err != nil || !pg.TelemetryAvailable || pg.StatsAvailable || len(pg.Items) != 1 || pg.Items[0].Telemetry == nil ||
				pg.Items[0].Telemetry.State != TelemetryReporting {
				t.Fatalf("list: %+v %v", pg, err)
			}
		})
	})

	t.Run("no grants on the statistics tables", func(t *testing.T) {
		e, id := setup(t)
		var tele []string
		for _, n := range opstats.GroupTableNames(opstats.GroupTelemetry) {
			tele = append(tele, "magnetico_stats."+n)
		}
		pool := e.webRolePool(`GRANT USAGE ON SCHEMA magnetico_stats, magnetico_ingest TO $ROLE`,
			`GRANT SELECT ON magnetico_stats.schema_migrations, magnetico_stats.stats_version, `+strings.Join(tele, ", ")+` TO $ROLE`,
			`GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_ingest TO $ROLE`)
		svc := NewService(pool)
		d, _, err := svc.Crawler(bg, admin, id)
		if err != nil || d.Crawler == nil || d.StatsAvailable || d.Telemetry.State != TelemetryReporting {
			t.Fatalf("telemetry must stay readable: %+v %v", d, err)
		}
		pg, _, err := svc.Crawlers(bg, admin, Cursor{})
		if err != nil || !pg.TelemetryAvailable || pg.StatsAvailable || pg.Items[0].Telemetry == nil {
			t.Fatalf("list: %+v %v", pg, err)
		}
		if o, _, err := svc.Overview(bg, admin); err != nil || o.Schema != StateUnavailable {
			t.Fatalf("the statistics are unavailable to this role: %v %v", o.Schema, err)
		}
		// #73's whole-schema status still decides: a pending migration makes
		// telemetry unavailable too.
		e.exec(`DELETE FROM magnetico_stats.schema_migrations WHERE id LIKE '%__add_crawler_telemetry'`)
		svc = NewService(pool)
		if d, _, err := svc.Crawler(bg, admin, id); err != nil || d.Telemetry.State != TelemetryUnavailable || !strings.Contains(d.Telemetry.Problem, "being upgraded") {
			t.Fatalf("pending: %+v %v", d.Telemetry, err)
		}
	})
}

// A telemetry series that cannot be read is a *TelemetryUnavailableError or
// the cached series of the query marked stale, never an empty series; an
// empty series is a successful read without observations (review of #72).
func TestTelemetrySeriesUnavailableIsNotEmpty(t *testing.T) {
	e, id := telEnv(t)
	q := TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeHour}
	s, f, err := e.svc.TelemetrySeries(bg, admin, q)
	if err != nil || f.Stale || len(s.Buckets) == 0 || line(s, "dht_results").Values == nil {
		t.Fatalf("empty read: %+v %+v %v", s, f, err)
	}
	for _, v := range line(s, "dht_results").Values {
		if v != nil {
			t.Fatal("a value without observations")
		}
	}
	// The telemetry tables do not answer. The short load budget only speeds up
	// the failures below: the successful read above had the default one.
	e.svc.telemetrySeries.loadTimeout = TelemetryReadTimeout / 2
	e.lockTables(opstats.GroupTableNames(opstats.GroupTelemetry)...)
	e.clk.t = e.clk.t.Add(2 * time.Minute) // past the cache TTL
	s2, f, err := e.svc.TelemetrySeries(bg, admin, q)
	if err != nil || !f.Stale || !f.FetchedAt.Equal(e.clk.t.Add(-2*time.Minute)) || len(s2.Buckets) != len(s.Buckets) {
		t.Fatalf("last known good: %+v %v", f, err)
	}
	_, _, err = e.svc.TelemetrySeries(bg, admin, TelemetryQuery{CrawlerID: id, Group: "dht", Range: RangeDay})
	var tu *TelemetryUnavailableError
	if !errors.As(err, &tu) || tu.Detail != telemetryReadProblem {
		t.Fatalf("uncached query: %v", err)
	}
	// Not readable by configuration: the role lacks the telemetry grants.
	pool := e.webRolePool(`GRANT USAGE ON SCHEMA magnetico_stats, magnetico_ingest TO $ROLE`,
		`GRANT SELECT ON magnetico_stats.schema_migrations, magnetico_stats.stats_version TO $ROLE`,
		`GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_ingest TO $ROLE`)
	_, _, err = NewService(pool).TelemetrySeries(bg, admin, q)
	if !errors.As(err, &tu) || tu.Detail != telemetryNotReadableProblem {
		t.Fatalf("not readable: %v", err)
	}
}

// The lines that raise a problem badge are pinned: errors, drops and refusals, never a
// load effect (the leech limit, the egress filter doing its job) or a resource gauge.
func TestTelemetryAlertLines(t *testing.T) {
	var got []string
	for _, g := range TelemetryGroups {
		for _, l := range telemetryGroups[g] {
			if !l.alert {
				continue
			}
			got = append(got, g+"/"+l.key)
			if l.unit != "per_s" && l.unit != "ratio" {
				t.Errorf("%s: an alert line is a rate or a ratio, not %q", l.key, l.unit)
			}
		}
	}
	want := []string{"dht/dht_udp_read_errors", "dht/dht_udp_write_errors", "precheck/precheck_errors", "precheck/precheck_dropped",
		"retrieval/leech_gate", "queue/enqueue_invalid", "queue/enqueue_too_large", "queue/enqueue_errors", "queue/dropped_queue_full",
		"queue/dropped_shutdown", "queue/queue_full_rejections", "queue/queue_checkpoint_failures", "delivery/send_retryable",
		"delivery/send_ambiguous", "delivery/send_unauthorized", "delivery/send_unrecognised", "delivery/send_guard_trips",
		"delivery/delivery_failing", "telemetry/telemetry_failed"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("alert lines:\n got %v\nwant %v", got, want)
	}
}

// The chart groups are numbered like the inventory's groups (telemetry.Group): the Details view
// titles its current values by the index of a metric's group, so a reordering on either side
// would silently mislabel them.
func TestTelemetryChartGroupsFollowTheInventoryGroups(t *testing.T) {
	if len(TelemetryGroups) != int(telemetry.NumGroups) {
		t.Fatalf("%d chart groups, %d inventory groups", len(TelemetryGroups), telemetry.NumGroups)
	}
	for g, name := range TelemetryGroups {
		for _, l := range telemetryGroups[name] {
			var m telemetry.Metric
			switch l.kind {
			case lineRate:
				m = telemetry.Counters[telemetry.CounterIndex(l.key)]
			case lineGauge:
				m = telemetry.Gauges[telemetry.GaugeIndex(l.key)]
			default:
				continue // counts and derived lines are not inventory metrics
			}
			if m.Group != telemetry.Group(g) {
				t.Errorf("%s/%s is in inventory group %d, chart group %d", name, l.key, m.Group, g)
			}
		}
	}
}
