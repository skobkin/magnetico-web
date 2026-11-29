package telemetry

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	wire "github.com/skobkin/magnetico-web/internal/telemetry"
)

const G = 15 * 60 * 1000 // the gap limit of rep() reports (interval 60 s)

func TestDecisionTable(t *testing.T) {
	e := newTEnv(t)
	ts := future
	step := func(crawler string, r *wire.Report, want Result) {
		t.Helper()
		ts = ts.Add(time.Minute)
		e.at(crawler, ts)
		e.mustSubmit(crawler, r, want)
	}
	state := func(crawler, col string) int64 {
		return e.int(`SELECT `+col+` FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1`, crawler)
	}

	t.Run("initial report within G is stored with its cumulative counters", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000101"
		s := wire.NewSessionID()
		step(c, rep(s, 1, 30_000, 11), Stored)
		if got := counterSum(e, "crawler_telemetry_minute", c); got != 11 {
			t.Fatalf("delta %d", got)
		}
		if e.int(`SELECT counter_ms FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1`, c) != 30_000 ||
			e.int(`SELECT sessions_started FROM magnetico_stats.crawler_telemetry_hour WHERE crawler_id = $1`, c) != 1 {
			t.Fatal("covered time or sessions_started")
		}
		// The next report: delta = current − last; a skipped seq counts missing.
		step(c, rep(s, 3, 150_000, 20), Stored)
		if got := counterSum(e, "crawler_telemetry_hour", c); got != 20 {
			t.Fatalf("total %d", got)
		}
		if state(c, "reports_missing") != 1 || state(c, "reports_stored") != 2 {
			t.Fatal("receipt diagnostics")
		}
		step(c, rep(s, 3, 150_000, 20), Duplicate)
		step(c, rep(s, 2, 90_000, 15), Stale)
		if counterSum(e, "crawler_telemetry_hour", c) != 20 || state(c, "reports_duplicate") != 1 || state(c, "reports_stale") != 1 {
			t.Fatal("duplicate or stale changed the series")
		}
	})
	t.Run("initial report beyond G is rebaselined", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000102"
		s := wire.NewSessionID()
		step(c, rep(s, 1, G+1, 11), Rebaselined)
		if counterSum(e, "crawler_telemetry_minute", c) != -1 || e.latestRow(c) == "" {
			t.Fatal("a rebaselined report wrote a series row, or no snapshot")
		}
		step(c, rep(s, 2, G+61_000, 30), Stored)
		if counterSum(e, "crawler_telemetry_minute", c) != 19 {
			t.Fatal("the delta after a rebaseline")
		}
	})
	t.Run("unknown session with seq > 1 is rebaselined", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000103"
		step(c, rep(wire.NewSessionID(), 5, 300_000, 11), Rebaselined)
		if state(c, "reports_rebaselined") != 1 {
			t.Fatal("receipt")
		}
	})
	t.Run("covered beyond G is rebaselined, the state advances", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000104"
		s := wire.NewSessionID()
		step(c, rep(s, 1, 30_000, 10), Stored)
		step(c, rep(s, 2, 30_000+G+1, 50), Rebaselined)
		step(c, rep(s, 3, 30_000+G+61_000, 55), Stored)
		if counterSum(e, "crawler_telemetry_hour", c) != 15 {
			t.Fatalf("total %d, want 10 + 5", counterSum(e, "crawler_telemetry_hour", c))
		}
	})
	t.Run("a decreasing counter or uptime is a reset", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000105"
		s := wire.NewSessionID()
		step(c, rep(s, 1, 30_000, 10), Stored)
		step(c, rep(s, 2, 90_000, 9), Rebaselined)
		step(c, rep(s, 3, 90_000, 12), Rebaselined) // uptime did not grow
		if state(c, "counter_resets") != 2 || counterSum(e, "crawler_telemetry_hour", c) != 10 {
			t.Fatal("resets")
		}
	})
	t.Run("final ends the session", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000106"
		s := wire.NewSessionID()
		step(c, rep(s, 1, 30_000, 10), Stored)
		f := rep(s, 2, 31_000, 12)
		f.Final = true
		step(c, f, Stored)
		before := e.latestRow(c)
		step(c, f, Duplicate)
		step(c, rep(s, 3, 90_000, 20), Ended)
		if e.latestRow(c) != before || state(c, "reports_after_end") != 1 || counterSum(e, "crawler_telemetry_hour", c) != 12 {
			t.Fatal("a report after the end changed something")
		}
		// A rebaselined final report also ends its session.
		s2 := wire.NewSessionID()
		f2 := rep(s2, 4, 300_000, 1)
		f2.Final = true
		step(c, f2, Rebaselined)
		step(c, rep(s2, 5, 360_000, 2), Ended)
	})
}

func TestSessionAdmissionIsAtomicAcrossInstances(t *testing.T) {
	e := newTEnv(t)
	other := newStore(t, e.dsn) // a second ingest instance
	stores := []*Store{e.s, other}
	var wg sync.WaitGroup
	results := make([]Result, 5)
	errs := make([]error, 5)
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = stores[i%2].Submit(bg, crawlerA, rep(wire.NewSessionID(), 1, 10_000, 1))
		}()
	}
	wg.Wait()
	counts := map[Result]int{}
	for i, r := range results {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		counts[r]++
	}
	if counts[Stored] != 4 || counts[Refused] != 1 {
		t.Fatalf("results %v, want 4 stored and 1 refused", counts)
	}
	if e.int(`SELECT count(*) FROM magnetico_stats.crawler_telemetry_session`) != 4 ||
		e.int(`SELECT reports_refused_sessions FROM magnetico_stats.crawler_telemetry_state`) != 1 {
		t.Fatal("rows")
	}
}

func TestOneReportThroughTwoInstancesIsCountedOnce(t *testing.T) {
	e := newTEnv(t)
	other := newStore(t, e.dsn)
	s := wire.NewSessionID()
	e.mustSubmit(crawlerA, rep(s, 1, 30_000, 10), Stored)
	r := rep(s, 2, 90_000, 25)
	var wg sync.WaitGroup
	res := make([]Result, 2)
	for i, st := range []*Store{e.s, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if res[i], err = st.Submit(bg, crawlerA, r); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if !(res[0] == Stored && res[1] == Duplicate || res[0] == Duplicate && res[1] == Stored) {
		t.Fatalf("results %v", res)
	}
	if got := counterSum(e, "crawler_telemetry_hour", crawlerA); got != 25 {
		t.Fatalf("total %d, want 25", got)
	}
}

func TestRetainedCapRefusesInsteadOfEvicting(t *testing.T) {
	e := newTEnv(t)
	// 64 ended sessions (not live, but retained).
	e.exec(`INSERT INTO magnetico_stats.crawler_telemetry_session (crawler_id, session_id, first_received_at, last_received_at, last_seq, last_uptime_ms, ended, last_interval_s, `+
		joinCols()+`) SELECT $1, gen_random_uuid(), now(), now(), 1, 1, true, 60, `+zeroList()+` FROM generate_series(1, 64)`, crawlerA)
	before := e.text(`SELECT string_agg(session_id::text, ',' ORDER BY session_id) FROM magnetico_stats.crawler_telemetry_session`)
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 10_000, 1), Refused)
	if e.text(`SELECT string_agg(session_id::text, ',' ORDER BY session_id) FROM magnetico_stats.crawler_telemetry_session`) != before {
		t.Fatal("a retained session was evicted")
	}
}

// A known session that went inactive (no advancing report for more than G)
// needs a live slot to become live again; a refused reactivation leaves its
// row, and so its deduplication state, unchanged (review of #72).
func TestReactivationRespectsTheLiveCap(t *testing.T) {
	e := newTEnv(t)
	old := wire.NewSessionID()
	e.at(crawlerA, future)
	e.mustSubmit(crawlerA, rep(old, 1, 10_000, 1), Stored)
	rowOf := func() string {
		return e.text(`SELECT t::text FROM magnetico_stats.crawler_telemetry_session t WHERE session_id = $1`, old.String())
	}
	before := rowOf()
	// 20 min later (G = 15 min) the old session is not live; four others are.
	var live []wire.SessionID
	for i := range MaxLiveSessions {
		e.at(crawlerA, future.Add(20*time.Minute+time.Duration(i)*time.Second))
		live = append(live, wire.NewSessionID())
		e.mustSubmit(crawlerA, rep(live[i], 1, 10_000, 1), Stored)
	}
	// An advancing report of the old session (covered 60 s: it would be stored).
	e.at(crawlerA, future.Add(21*time.Minute))
	e.mustSubmit(crawlerA, rep(old, 2, 70_000, 5), Refused)
	if got := rowOf(); got != before {
		t.Fatalf("a refused reactivation changed the session row:\n%s\n%s", got, before)
	}
	if n := e.int(`SELECT reports_refused_sessions FROM magnetico_stats.crawler_telemetry_state`); n != 1 {
		t.Fatalf("reports_refused_sessions %d, want 1", n)
	}
	// Non-advancing reports of the inactive session decide as before.
	e.at(crawlerA, future.Add(22*time.Minute))
	e.mustSubmit(crawlerA, rep(old, 1, 10_000, 1), Duplicate)
	// One live session ends: the slot frees and the same report is stored
	// against the preserved state (delta 5 - 1 for each counter).
	e.at(crawlerA, future.Add(23*time.Minute))
	fin := rep(live[0], 2, 70_000, 2)
	fin.Final = true
	e.mustSubmit(crawlerA, fin, Stored)
	e.at(crawlerA, future.Add(24*time.Minute))
	e.mustSubmit(crawlerA, rep(old, 2, 70_000, 5), Stored)
	if n := e.int(`SELECT dht_results FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1 AND bucket_start = $2`,
		crawlerA, future.Add(24*time.Minute)); n != 4 {
		t.Fatalf("the reactivated delta is %d, want 4", n)
	}
	// A live session at the cap is never refused for its own reports.
	e.at(crawlerA, future.Add(25*time.Minute))
	e.mustSubmit(crawlerA, rep(live[1], 2, 70_000, 2), Stored)
}

// withInterval sets the report's telemetry_interval_s (G = max(5 × it, 15 min)).
func withInterval(r *wire.Report, s int64) *wire.Report {
	r.Config[wire.ConfigIndex("telemetry_interval_s")] = s
	return r
}

// Each session is live by its own gap limit, from the interval of its last
// accepted report, never by the incoming report's (review of #72). The
// report's own G still decides its gap (covered > G) as before.
func TestLivenessUsesEachSessionsOwnInterval(t *testing.T) {
	t.Run("long-interval sessions stay live for a short-interval newcomer", func(t *testing.T) {
		e := newTEnv(t)
		for i := range MaxLiveSessions {
			e.at(crawlerA, future.Add(time.Duration(i)*time.Second))
			e.mustSubmit(crawlerA, withInterval(rep(wire.NewSessionID(), 1, 10_000, 1), 900), Stored) // G = 75 min
		}
		// 20 min later: past a 15-min G, within the four sessions' 75 min.
		e.at(crawlerA, future.Add(20*time.Minute))
		e.mustSubmit(crawlerA, withInterval(rep(wire.NewSessionID(), 1, 10_000, 1), 15), Refused)
		// Past their own G they are no longer live.
		e.at(crawlerA, future.Add(76*time.Minute))
		e.mustSubmit(crawlerA, withInterval(rep(wire.NewSessionID(), 1, 10_000, 1), 15), Stored)
	})
	t.Run("short-interval sessions are not live for a long-interval newcomer", func(t *testing.T) {
		e := newTEnv(t)
		for i := range MaxLiveSessions {
			e.at(crawlerA, future.Add(time.Duration(i)*time.Second))
			e.mustSubmit(crawlerA, withInterval(rep(wire.NewSessionID(), 1, 10_000, 1), 15), Stored) // G = 15 min
		}
		// 20 min later the four are past their own G, within the newcomer's 75 min.
		e.at(crawlerA, future.Add(20*time.Minute))
		e.mustSubmit(crawlerA, withInterval(rep(wire.NewSessionID(), 1, 10_000, 1), 900), Stored)
	})
	t.Run("reactivation is judged by the session's own interval", func(t *testing.T) {
		e := newTEnv(t)
		old := wire.NewSessionID()
		e.at(crawlerA, future)
		e.mustSubmit(crawlerA, withInterval(rep(old, 1, 10_000, 1), 60), Stored) // G = 15 min
		e.at(crawlerA, future.Add(20*time.Minute))
		for range MaxLiveSessions {
			e.mustSubmit(crawlerA, withInterval(rep(wire.NewSessionID(), 1, 10_000, 1), 900), Stored)
		}
		// The old session's next report carries a 900 s interval: by that G
		// it would still look live and be stored as a fifth live session.
		e.at(crawlerA, future.Add(21*time.Minute))
		r := withInterval(rep(old, 2, 70_000, 5), 900)
		e.mustSubmit(crawlerA, r, Refused)
		if n := e.int(`SELECT last_interval_s FROM magnetico_stats.crawler_telemetry_session WHERE session_id = $1`, old.String()); n != 60 {
			t.Fatalf("a refused reactivation changed last_interval_s to %d", n)
		}
	})
	t.Run("an accepted report records its interval", func(t *testing.T) {
		e := newTEnv(t)
		s := wire.NewSessionID()
		e.at(crawlerA, future)
		e.mustSubmit(crawlerA, withInterval(rep(s, 1, 10_000, 1), 60), Stored)
		e.at(crawlerA, future.Add(time.Minute))
		e.mustSubmit(crawlerA, withInterval(rep(s, 2, 70_000, 2), 300), Stored)
		if n := e.int(`SELECT last_interval_s FROM magnetico_stats.crawler_telemetry_session WHERE session_id = $1`, s.String()); n != 300 {
			t.Fatalf("last_interval_s %d, want 300", n)
		}
		// A duplicate does not advance the session, nor its interval.
		e.mustSubmit(crawlerA, withInterval(rep(s, 2, 70_000, 2), 900), Duplicate)
		if n := e.int(`SELECT last_interval_s FROM magnetico_stats.crawler_telemetry_session WHERE session_id = $1`, s.String()); n != 300 {
			t.Fatalf("a duplicate changed last_interval_s to %d", n)
		}
	})
	t.Run("the per-report gap uses the report's own interval", func(t *testing.T) {
		e := newTEnv(t)
		s := wire.NewSessionID()
		e.at(crawlerA, future)
		e.mustSubmit(crawlerA, withInterval(rep(s, 1, 10_000, 1), 15), Stored)
		// covered 20 min: past the session's last G (15 min), within this
		// report's own (75 min), so it is stored.
		e.at(crawlerA, future.Add(20*time.Minute))
		e.mustSubmit(crawlerA, withInterval(rep(s, 2, 10_000+20*60_000, 2), 900), Stored)
	})
}

func joinCols() string {
	s := ""
	for i, c := range sessionCounterColumns {
		if i > 0 {
			s += ", "
		}
		s += c
	}
	return s
}

func zeroList() string {
	s := ""
	for i := range wire.NumCounters {
		if i > 0 {
			s += ", "
		}
		s += "0"
	}
	return s
}

// Duplicate, stale, ended, refused and rate-limited reports never change the
// snapshot or the freshness clock (spec §5.4).
func TestStaleReportsNeverOverwriteTheSnapshot(t *testing.T) {
	e := newTEnv(t)
	s := wire.NewSessionID()
	e.at(crawlerA, future)
	e.mustSubmit(crawlerA, rep(s, 1, 30_000, 10), Stored)
	f := rep(s, 2, 40_000, 11)
	e.at(crawlerA, future.Add(time.Minute))
	e.mustSubmit(crawlerA, f, Stored)
	want := e.latestRow(crawlerA)
	other := func(r *wire.Report) *wire.Report {
		r.Build.Version = "9.9.9"
		r.Config[wire.ConfigIndex("leech_max_active")] = 4000
		r.Gauges[wire.GaugeIndex("queue_bytes")] = wire.Gauge{Present: true, Last: 999, Min: 999, Max: 999, Sum: 999, N: 1}
		return r
	}
	at := future.Add(2 * time.Minute)
	e.at(crawlerA, at)
	e.mustSubmit(crawlerA, other(rep(s, 2, 40_000, 11)), Duplicate)
	e.mustSubmit(crawlerA, other(rep(s, 1, 30_000, 10)), Stale)
	if got := e.latestRow(crawlerA); got != want {
		t.Fatalf("a duplicate or stale report changed the snapshot:\n%s\n%s", got, want)
	}
	// Ended: finish the session, then send a later one.
	fin := rep(s, 3, 41_000, 12)
	fin.Final = true
	e.mustSubmit(crawlerA, fin, Stored)
	want = e.latestRow(crawlerA)
	e.mustSubmit(crawlerA, other(rep(s, 4, 100_000, 13)), Ended)
	if got := e.latestRow(crawlerA); got != want {
		t.Fatal("a report after the end changed the snapshot")
	}
	// Refused: fill the live sessions.
	for range 4 {
		e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 5, 300_000, 1), Rebaselined)
	}
	want = e.latestRow(crawlerA)
	e.mustSubmit(crawlerA, other(rep(wire.NewSessionID(), 1, 1000, 1)), Refused)
	if got := e.latestRow(crawlerA); got != want {
		t.Fatalf("a refused report changed the snapshot:\n%s\n%s", got, want)
	}
	// Rate limited: the window is full.
	e.exec(`UPDATE magnetico_stats.crawler_telemetry_state SET rate_window_reports = 16 WHERE crawler_id = $1`, crawlerA)
	_, err := e.submit(crawlerA, other(rep(wire.NewSessionID(), 1, 1000, 1)))
	var rl *RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter < 1 || rl.RetryAfter > 60 {
		t.Fatalf("rate limit: %v", err)
	}
	if got := e.latestRow(crawlerA); got != want {
		t.Fatal("a rate-limited report changed the snapshot")
	}
	if e.int(`SELECT reports_rate_limited FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1`, crawlerA) != 1 {
		t.Fatal("rate-limited counter")
	}
}

// Advancing reports of two sessions update the snapshot in strictly
// increasing receipt order, also when the database clock steps back.
func TestSnapshotOrderAndClockStepBack(t *testing.T) {
	e := newTEnv(t)
	a, b := wire.NewSessionID(), wire.NewSessionID()
	e.at(crawlerA, future) // the clock "stepped back": receipt times continue after the last one
	var last time.Time
	for i, r := range []*wire.Report{rep(a, 1, 1000, 1), rep(b, 1, 1000, 1), rep(a, 2, 61_000, 2), rep(b, 2, 61_000, 2)} {
		e.mustSubmit(crawlerA, r, Stored)
		var at time.Time
		var sess string
		if err := e.pool.QueryRow(bg, `SELECT last_report_at, session_id::text FROM magnetico_stats.crawler_telemetry_latest WHERE crawler_id = $1`, crawlerA).Scan(&at, &sess); err != nil {
			t.Fatal(err)
		}
		if !at.After(last) || sess != r.SessionID.String() {
			t.Fatalf("report %d: last_report_at %v after %v, session %s", i, at, last, sess)
		}
		if i == 0 && !at.Equal(future) {
			t.Fatalf("receipt %v, want %v", at, future)
		}
		last = at
	}
	if d := last.Sub(future); d != 3*time.Microsecond {
		t.Fatalf("receipt times %v apart: each is the previous + 1 µs", d)
	}
}

func TestSentAtNeverChangesADecision(t *testing.T) {
	e := newTEnv(t)
	s := wire.NewSessionID()
	for i, sent := range []int64{wire.SentAtMin, 1_764_400_000_000, wire.SentAtMax - 1} {
		r := rep(s, 1, 30_000, 10)
		r.SentAt = sent
		want := Stored
		if i > 0 {
			want = Duplicate
		}
		e.mustSubmit(crawlerA, r, want)
	}
	skew := e.int(`SELECT clock_skew_ms FROM magnetico_stats.crawler_telemetry_latest`)
	if skew >= 0 || skew < -wire.ClockSkewMax {
		t.Fatalf("clock skew %d: 2020 is before the receipt time", skew)
	}
	// A receipt time in 2105: the skew of a 2020 clock is clamped to the bound.
	e.at(crawlerA, time.Date(2105, 1, 1, 0, 0, 0, 0, time.UTC))
	r := rep(s, 2, 90_000, 11)
	r.SentAt = wire.SentAtMin
	e.mustSubmit(crawlerA, r, Stored)
	if got := e.int(`SELECT clock_skew_ms FROM magnetico_stats.crawler_telemetry_latest`); got != -wire.ClockSkewMax {
		t.Fatalf("clamped skew %d", got)
	}
}

// Multi-session buckets at each resolution (spec §5.5).
func TestMultiSessionBucketsAtEachResolution(t *testing.T) {
	e := newTEnv(t)
	flags := func(crawler string, ts time.Time) (minute, five, hour bool) {
		t.Helper()
		q := func(table string, b time.Time) bool {
			var v bool
			if err := e.pool.QueryRow(bg, `SELECT multi_session FROM magnetico_stats.`+table+` WHERE crawler_id = $1 AND bucket_start = $2`, crawler, b).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		return q("crawler_telemetry_minute", ts.Truncate(time.Minute)), q("crawler_telemetry_5min", ts.Truncate(5*time.Minute)), q("crawler_telemetry_hour", ts.Truncate(time.Hour))
	}
	t.Run("same minute", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000201"
		ts := future.Add(7 * time.Minute)
		e.at(c, ts)
		e.mustSubmit(c, rep(wire.NewSessionID(), 1, 1000, 3), Stored)
		if m, f, h := flags(c, ts); m || f || h {
			t.Fatal("one session flagged")
		}
		e.mustSubmit(c, rep(wire.NewSessionID(), 1, 1000, 4), Stored)
		if m, f, h := flags(c, ts); !m || !f || !h {
			t.Fatalf("flags %v %v %v", m, f, h)
		}
		if counterSum(e, "crawler_telemetry_minute", c) != 7 {
			t.Fatal("counts are kept")
		}
	})
	t.Run("different minutes of one hour", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000202"
		t1, t2 := future.Add(time.Hour+time.Minute), future.Add(time.Hour+20*time.Minute)
		e.at(c, t1)
		e.mustSubmit(c, rep(wire.NewSessionID(), 1, 1000, 3), Stored)
		e.at(c, t2)
		e.mustSubmit(c, rep(wire.NewSessionID(), 1, 1000, 4), Stored)
		m1, f1, h1 := flags(c, t1)
		m2, f2, h2 := flags(c, t2)
		if m1 || f1 || m2 || f2 || !h1 || !h2 {
			t.Fatalf("flags %v %v %v / %v %v %v: only the hour", m1, f1, h1, m2, f2, h2)
		}
	})
	t.Run("a restart is flagged conservatively", func(t *testing.T) {
		c := "00000000-0000-4000-8000-000000000203"
		ts := future.Add(3 * time.Hour)
		old := wire.NewSessionID()
		e.at(c, ts)
		f := rep(old, 1, 1000, 3)
		f.Final = true
		e.mustSubmit(c, f, Stored)
		e.mustSubmit(c, rep(wire.NewSessionID(), 1, 500, 1), Stored)
		if m, _, _ := flags(c, ts); !m {
			t.Fatal("the restart's minute is not flagged")
		}
	})
}

// A gap-spanning report: its counts and covered time land in the receipt
// minute only, no row is written for the missing minutes, gap_reports is set.
func TestGapSpanningReport(t *testing.T) {
	e := newTEnv(t)
	s := wire.NewSessionID()
	e.at(crawlerA, future)
	e.mustSubmit(crawlerA, rep(s, 1, 60_000, 10), Stored)
	e.at(crawlerA, future.Add(10*time.Minute))
	e.mustSubmit(crawlerA, rep(s, 2, 660_000, 30), Stored)
	if n := e.int(`SELECT count(*) FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1`, crawlerA); n != 2 {
		t.Fatalf("%d minute rows, want 2 (no row for the missing minutes)", n)
	}
	var cms, gaps, d int64
	if err := e.pool.QueryRow(bg, `SELECT counter_ms, gap_reports, dht_results FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1 AND bucket_start = $2`,
		crawlerA, future.Add(10*time.Minute)).Scan(&cms, &gaps, &d); err != nil {
		t.Fatal(err)
	}
	if cms != 600_000 || gaps != 1 || d != 20 {
		t.Fatalf("counter_ms %d gap_reports %d delta %d", cms, gaps, d)
	}
}

// 1 Hz gauges may be null (a short final report): nothing is added to the
// bucket, and the snapshot's last value becomes NULL.
func TestNullGauges(t *testing.T) {
	e := newTEnv(t)
	s := wire.NewSessionID()
	e.at(crawlerA, future)
	e.mustSubmit(crawlerA, rep(s, 1, 60_000, 10), Stored)
	f := rep(s, 2, 60_400, 11)
	f.IntervalMs, f.Final = 400, true
	for i, g := range wire.Gauges {
		if g.Sampling == wire.Hz1 {
			f.Gauges[i] = wire.Gauge{}
		}
	}
	e.mustSubmit(crawlerA, f, Stored)
	var n, sum, lo, hi int64
	if err := e.pool.QueryRow(bg, `SELECT leech_active_n, leech_active_sum, leech_active_min, leech_active_max FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1`,
		crawlerA).Scan(&n, &sum, &lo, &hi); err != nil {
		t.Fatal(err)
	}
	if n != 1 || sum != 5 || lo != 5 || hi != 5 {
		t.Fatalf("n %d sum %d min %d max %d: the null gauge added something", n, sum, lo, hi)
	}
	if e.int(`SELECT leech_active_last FROM magnetico_stats.crawler_telemetry_latest`) != -1 {
		t.Fatal("the snapshot kept an older value")
	}
	if e.int(`SELECT queue_bytes_last FROM magnetico_stats.crawler_telemetry_latest`) != 7 {
		t.Fatal("report-time gauge")
	}
}

// Saturating additions at C in every resolution, counted in saturated.
func TestOverflowSaturatesInEveryResolution(t *testing.T) {
	e := newTEnv(t)
	C := wire.Cap
	e.at(crawlerA, future)
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 1000, C), Stored) // delta = C
	// Near-saturated rows in every resolution.
	for _, table := range []string{"crawler_telemetry_minute", "crawler_telemetry_5min", "crawler_telemetry_hour"} {
		e.exec(`UPDATE magnetico_stats.`+table+` SET counter_ms = $1, leech_active_sum = $1, leech_active_n = $1, dht_messages_sent = $2 WHERE crawler_id = $3`, C-1, C-5, crawlerA)
	}
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 3), Stored)
	for _, table := range []string{"crawler_telemetry_minute", "crawler_telemetry_5min", "crawler_telemetry_hour"} {
		var d, cms, sum, n, sent, sat int64
		if err := e.pool.QueryRow(bg, `SELECT dht_results, counter_ms, leech_active_sum, leech_active_n, dht_messages_sent, saturated FROM magnetico_stats.`+table+` WHERE crawler_id = $1`,
			crawlerA).Scan(&d, &cms, &sum, &n, &sent, &sat); err != nil {
			t.Fatal(err)
		}
		if d != C || cms != C || sum != C || n != C || sent != C-2 {
			t.Errorf("%s: %d %d %d %d %d", table, d, cms, sum, n, sent)
		}
		// Every counter except dht_messages_sent was at C (58 of 59 counters), plus
		// counter_ms and the gauge sum; n = C-1+1 = C does not saturate.
		if sat < 60 {
			t.Errorf("%s: saturated = %d", table, sat)
		}
	}
	// Delta computation at C: a counter at C stays at C.
	if e.int(`SELECT c_dht_results FROM magnetico_stats.crawler_telemetry_session LIMIT 1`) > C {
		t.Fatal("session counter beyond C")
	}
}

// The ambiguous commit (the #73 commit-proxy pattern): whether the cut
// COMMIT applied or not, the next report's delta is relative to the state
// that was committed, so there is no double count and no lost total.
func TestAmbiguousCommit(t *testing.T) {
	for _, mode := range []cutMode{cutAfterCommit, cutBeforeCommit} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			e := newTEnv(t)
			s := wire.NewSessionID()
			e.mustSubmit(crawlerA, rep(s, 1, 30_000, 10), Stored)
			proxied := newStore(t, startCommitProxy(t, e.dsn, mode, "crawler_telemetry_minute AS t"))
			if _, err := proxied.Submit(bg, crawlerA, rep(s, 2, 90_000, 25)); !errors.Is(err, ErrStorage) {
				t.Fatalf("the cut commit reported %v", err)
			}
			e.mustSubmit(crawlerA, rep(s, 3, 150_000, 40), Stored)
			if got := counterSum(e, "crawler_telemetry_hour", crawlerA); got != 40 {
				t.Fatalf("total %d, want 40", got)
			}
		})
	}
}

func TestDatabaseRateWindow(t *testing.T) {
	e := newTEnv(t)
	ts := future.Add(30 * time.Second)
	e.at(crawlerA, ts)
	s := wire.NewSessionID()
	for i := int64(1); i <= RateLimit; i++ {
		e.mustSubmit(crawlerA, rep(s, i, 1000*i, i), Stored)
	}
	_, err := e.submit(crawlerA, rep(s, 17, 17_000, 17))
	var rl *RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter != 30 {
		t.Fatalf("17th report: %v", err)
	}
	// The next minute opens a new window.
	e.at(crawlerA, ts.Add(time.Minute))
	e.mustSubmit(crawlerA, rep(s, 17, 77_000, 17), Stored)
}

// The rate window follows the database clock, not the clamped receipt time
// (spec §3.3, I8): after the clock steps back, receipt times continue after
// the last one, in its minute, but a new window opens at once instead of the
// crawler staying limited until the clock catches up (review of #72).
func TestRateWindowAfterAClockStepBack(t *testing.T) {
	e := newTEnv(t)
	ts := future.Add(30 * time.Second)
	e.at(crawlerA, ts)
	s := wire.NewSessionID()
	seq := int64(0)
	next := func() *wire.Report { seq++; return rep(s, seq, 1000*seq, seq) }
	for range RateLimit {
		e.mustSubmit(crawlerA, next(), Stored)
	}
	lastReceipt := func() time.Time {
		var at time.Time
		if err := e.pool.QueryRow(bg, `SELECT last_received_at FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1`, crawlerA).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at.UTC()
	}
	before := lastReceipt()
	// The database clock steps back one hour; last_received_at stays.
	back := ts.Add(-time.Hour - 15*time.Second) // 15 s into its minute
	e.clock = &back
	for i := range RateLimit {
		e.mustSubmit(crawlerA, next(), Stored)
		if at := lastReceipt(); !at.After(before) || at.Truncate(time.Minute) != ts.Truncate(time.Minute) {
			t.Fatalf("report %d after the step: receipt %v, want after %v in the same minute", i, at, before)
		} else {
			before = at
		}
	}
	var start time.Time
	var n int64
	if err := e.pool.QueryRow(bg, `SELECT rate_window_start, rate_window_reports FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1`,
		crawlerA).Scan(&start, &n); err != nil {
		t.Fatal(err)
	}
	if !start.UTC().Equal(back.Truncate(time.Minute)) || n != RateLimit {
		t.Fatalf("window %v with %d reports, want %v with %d", start.UTC(), n, back.Truncate(time.Minute), RateLimit)
	}
	// The window on the database clock is still enforced, Retry-After by it.
	_, err := e.submit(crawlerA, next())
	var rl *RateLimitedError
	if !errors.As(err, &rl) || rl.RetryAfter != 45 {
		t.Fatalf("17th report after the step: %v, want Retry-After 45", err)
	}
	// The clock returns forward: another new window.
	fwd := ts.Add(2 * time.Minute)
	e.clock = &fwd
	e.mustSubmit(crawlerA, rep(s, seq, 1000*seq, seq), Stored)
	if got := e.int(`SELECT sum(reports) FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1`, crawlerA); got != 2*RateLimit+1 {
		t.Fatalf("%d stored reports, want %d", got, 2*RateLimit+1)
	}
	if got := e.int(`SELECT reports_rate_limited FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1`, crawlerA); got != 1 {
		t.Fatalf("reports_rate_limited %d, want 1", got)
	}
}
