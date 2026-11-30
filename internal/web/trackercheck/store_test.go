package trackercheck

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/advisory"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/webschema"
	"github.com/skobkin/magnetico-web/persistence"
)

func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

var bg = context.Background()

type dbEnv struct {
	t       *testing.T
	owner   *pgxpool.Pool
	runtime *pgxpool.Pool // only the documented runtime privileges this package uses
	role    string        // the runtime pool's role
	ids     []int64
}

// newDB creates the web schema and replaces the seeded public list with
// trackers on documentation addresses: nothing here probes them.
func newDB(t *testing.T) *dbEnv {
	t.Helper()
	cl := pgtest.IntegrationCluster(t)
	dsn := cl.TestDatabase(t)
	if err := persistence.InitSchema(bg, dsn); err != nil {
		t.Fatal(err)
	}
	if _, err := webschema.Init(bg, dsn); err != nil {
		t.Fatal(err)
	}
	owner, err := pgxpool.New(bg, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	e := &dbEnv{t: t, owner: owner}
	e.exec(`DELETE FROM magnetico_web.trackers`)
	for i, u := range []string{"udp://192.0.2.1:6969/announce", "http://192.0.2.2/announce", "wss://192.0.2.3/announce"} {
		var id int64
		if err := owner.QueryRow(bg, `INSERT INTO magnetico_web.trackers (url, position) VALUES ($1, $2) RETURNING id`, u, i+1).Scan(&id); err != nil {
			t.Fatal(err)
		}
		e.ids = append(e.ids, id)
	}

	role := "trk_" + pgtest.RandomSuffix()
	e.role = role
	q := pgtest.QuoteIdent(role)
	e.exec(`CREATE ROLE ` + q + ` LOGIN`)
	e.exec(`GRANT USAGE ON SCHEMA magnetico_web TO ` + q)
	e.exec(`GRANT SELECT ON magnetico_web.trackers TO ` + q)
	e.exec(`GRANT SELECT, INSERT, UPDATE ON magnetico_web.tracker_status TO ` + q)
	t.Cleanup(func() {
		if c, err := pgx.Connect(bg, dsn); err == nil {
			_, _ = c.Exec(bg, `DROP OWNED BY `+q)
			c.Close(bg)
		}
		if c, err := pgx.Connect(bg, cl.AdminDSN); err == nil {
			_, _ = c.Exec(bg, `DROP ROLE IF EXISTS `+q)
			c.Close(bg)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = role
	if e.runtime, err = pgxpool.NewWithConfig(bg, cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.runtime.Close)
	return e
}

func (e *dbEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.owner.Exec(bg, sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

type statusRow struct {
	checkedAt time.Time
	outcome   string
	latency   *int32
	attempts  int16
	detail    *string
	lastOK    *time.Time
	failures  int32
}

func (e *dbEnv) status(id int64) (statusRow, bool) {
	e.t.Helper()
	var r statusRow
	err := e.owner.QueryRow(bg, `SELECT checked_at, outcome, latency_ms, attempts, detail, last_ok_at, consecutive_failures
FROM magnetico_web.tracker_status WHERE tracker_id = $1`, id).Scan(&r.checkedAt, &r.outcome, &r.latency, &r.attempts, &r.detail, &r.lastOK, &r.failures)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return r, true
}

func TestStoreRecordsStreaksAsTheRuntimeRole(t *testing.T) {
	e := newDB(t)
	s := NewStore(e.runtime)
	targets, err := s.Targets(bg)
	if err != nil || len(targets) != 3 || targets[0].ID != e.ids[0] || targets[2].Position != 3 {
		t.Fatalf("targets %+v %v", targets, err)
	}
	if _, ok, err := s.NewestCheck(bg); ok || err != nil {
		t.Fatalf("newest check on an empty table: %v %v", ok, err)
	}
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	run := func(at time.Time, outcomes ...Outcome) {
		t.Helper()
		var res []Checked
		for i, o := range outcomes {
			res = append(res, Checked{Target: targets[i], Result: Result{Outcome: o, Latency: 42 * time.Millisecond, Detail: string(o), Attempts: 2}})
		}
		if err := s.Record(bg, at, res); err != nil {
			t.Fatal(err)
		}
	}
	run(t0, OK, Timeout, Unsupported)
	ok, _ := e.status(e.ids[0])
	if ok.outcome != "ok" || ok.lastOK == nil || !ok.lastOK.Equal(t0) || ok.failures != 0 || ok.attempts != 2 || ok.latency == nil || *ok.latency != 42 {
		t.Fatalf("first ok row %+v", ok)
	}
	if dead, _ := e.status(e.ids[1]); dead.failures != 1 || dead.lastOK != nil || dead.detail == nil || *dead.detail != "timeout" {
		t.Fatalf("first failure row %+v", dead)
	}
	if ws, _ := e.status(e.ids[2]); ws.outcome != "unsupported" || ws.failures != 0 || ws.lastOK != nil {
		t.Fatalf("unsupported row %+v", ws)
	}

	t1 := t0.Add(24 * time.Hour)
	run(t1, ConnectError, Timeout, Unsupported)
	run(t1.Add(24*time.Hour), DNSError, OK, Unsupported)
	first, _ := e.status(e.ids[0])
	if first.outcome != "dns_error" || first.failures != 2 || first.lastOK == nil || !first.lastOK.Equal(t0) {
		t.Fatalf("failing row keeps the last success: %+v", first)
	}
	if second, _ := e.status(e.ids[1]); second.failures != 0 || second.lastOK == nil || !second.lastOK.Equal(t1.Add(24*time.Hour)) {
		t.Fatalf("recovered row %+v", second)
	}
	if newest, ok, err := s.NewestCheck(bg); !ok || err != nil || !newest.Equal(t1.Add(24*time.Hour)) {
		t.Fatalf("newest check %v %v %v", newest, ok, err)
	}

	// A result without latency or detail stores NULLs.
	if err := s.Record(bg, t1, []Checked{{Target: targets[0], Result: Result{Outcome: Timeout, Attempts: 1}}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.status(e.ids[0]); r.latency != nil || r.detail != nil || r.failures != 3 {
		t.Fatalf("row without latency or detail %+v", r)
	}

	// A latency under 1 ms is stored as 1 ms, not 0.
	if err := s.Record(bg, t1, []Checked{{Target: targets[0], Result: Result{Outcome: OK, Latency: 300 * time.Microsecond, Attempts: 1}}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.status(e.ids[0]); r.latency == nil || *r.latency != 1 {
		t.Fatalf("sub-millisecond latency stored as %v", r.latency)
	}
}

// A tracker removed while a check ran is skipped, and removing a tracker
// removes its row, also for a role without DELETE on tracker_status.
func TestRemovedTrackersLoseTheirStatus(t *testing.T) {
	e := newDB(t)
	s := NewStore(e.runtime)
	targets, err := s.Targets(bg)
	if err != nil {
		t.Fatal(err)
	}
	all := []Checked{{Target: targets[0], Result: Result{Outcome: OK, Attempts: 1}}, {Target: targets[1], Result: Result{Outcome: OK, Attempts: 1}}}
	if err := s.Record(bg, time.Now(), all); err != nil {
		t.Fatal(err)
	}
	role := "op_" + pgtest.RandomSuffix()
	q := pgtest.QuoteIdent(role)
	e.exec(`CREATE ROLE ` + q)
	t.Cleanup(func() { _, _ = e.owner.Exec(bg, `DROP OWNED BY `+q); _, _ = e.owner.Exec(bg, `DROP ROLE IF EXISTS `+q) })
	e.exec(`GRANT USAGE ON SCHEMA magnetico_web TO ` + q)
	e.exec(`GRANT SELECT, DELETE ON magnetico_web.trackers TO ` + q)
	err = pgx.BeginFunc(bg, e.owner, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bg, `SET LOCAL ROLE `+q); err != nil {
			return err
		}
		_, err := tx.Exec(bg, `DELETE FROM magnetico_web.trackers WHERE id = $1`, e.ids[0])
		return err
	})
	if err != nil {
		t.Fatalf("operator-like delete: %v", err)
	}
	if _, ok := e.status(e.ids[0]); ok {
		t.Fatal("the removed tracker kept its status row")
	}
	e.exec(`DELETE FROM magnetico_web.trackers WHERE id = $1`, e.ids[1])
	if err := s.Record(bg, time.Now(), all); err != nil {
		t.Fatalf("recording removed trackers: %v", err)
	}
	var n int
	if err := e.owner.QueryRow(bg, `SELECT count(*) FROM magnetico_web.tracker_status`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d rows, %v", n, err)
	}
}

func TestLockIsExclusive(t *testing.T) {
	e := newDB(t)
	s := NewStore(e.runtime)
	unlock, err := s.Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(bg); !errors.Is(err, ErrBusy) {
		t.Fatalf("second lock: %v", err)
	}
	unlock()
	again, err := s.Lock(bg)
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	again()
}

func testJob(e *dbEnv, probe func(context.Context, string) Result) *Job {
	return &Job{
		store: NewStore(e.runtime), runner: &Runner{Probe: probe, Attempts: 1}, interval: time.Hour, first: 10 * time.Millisecond,
		log: slog.New(slog.DiscardHandler), now: time.Now, jitter: func(d time.Duration) time.Duration { return d }, offset: time.Hour,
	}
}

func TestJobSchedulesFromTheNewestCheck(t *testing.T) {
	e := newDB(t)
	j := testJob(e, nil)
	due := func() time.Duration {
		t.Helper()
		d, err := j.untilDue(bg)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := due(); d > 0 {
		t.Fatalf("never checked: due in %v", d)
	}
	targets, _ := j.store.Targets(bg)
	record := func(i int, at time.Time) {
		t.Helper()
		if err := j.store.Record(bg, at, []Checked{{Target: targets[i], Result: Result{Outcome: OK, Attempts: 1}}}); err != nil {
			t.Fatal(err)
		}
	}
	record(0, time.Now().Add(-20*time.Minute))
	if d := due(); d < 39*time.Minute || d > 40*time.Minute {
		t.Fatalf("checked 20 minutes ago with a 1 h interval: due in %v", d)
	}
	j.lastRun = time.Now() // a run of this process that recorded nothing (an empty list)
	if d := due(); d < 59*time.Minute {
		t.Fatalf("the last run is ignored: due in %v", d)
	}
	j.lastRun = time.Time{}
	record(1, time.Now().Add(-3*time.Hour)) // an older result of another tracker does not move the schedule back
	if d := due(); d < 39*time.Minute {
		t.Fatalf("an older result moved the schedule: due in %v", d)
	}
	e.exec(`UPDATE magnetico_web.tracker_status SET checked_at = now() - interval '3 hours'`)
	if d := due(); d > 0 {
		t.Fatalf("overdue: due in %v", d)
	}
	// A result from a clock far ahead (another host) does not postpone the
	// check; one within the tolerated skew counts.
	e.exec(`UPDATE magnetico_web.tracker_status SET checked_at = now() + interval '3 hours'`)
	if d := due(); d > 0 {
		t.Fatalf("a result 3 h in the future postponed the check: due in %v", d)
	}
	e.exec(`UPDATE magnetico_web.tracker_status SET checked_at = now() + interval '2 minutes'`)
	if d := due(); d < 61*time.Minute {
		t.Fatalf("a result within the tolerated clock skew is ignored: due in %v", d)
	}
	if tenPercent(time.Hour) < 54*time.Minute || tenPercent(time.Hour) > 66*time.Minute {
		t.Fatal("jitter outside ±10 %")
	}
}

func TestJobRunsRecordsAndStops(t *testing.T) {
	e := newDB(t)
	var probes atomic.Int32
	j := testJob(e, func(_ context.Context, u string) Result {
		probes.Add(1)
		return Result{Outcome: Timeout, Detail: "no reply"}
	})
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { j.Run(ctx); close(done) }()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if r, ok := e.status(e.ids[0]); ok && r.outcome == "timeout" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the job recorded nothing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond) // the next run is an interval away: no second run
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not stop")
	}
	if n := probes.Load(); n != 3 {
		t.Fatalf("%d probes for 3 trackers in one run", n)
	}
}

// A check recorded by another process postpones the scheduled run.
func TestJobWaitsForAResultRecordedElsewhere(t *testing.T) {
	e := newDB(t)
	j := testJob(e, func(context.Context, string) Result {
		t.Error("probed although a check was just recorded")
		return Result{Outcome: OK}
	})
	targets, _ := j.store.Targets(bg)
	if err := j.store.Record(bg, time.Now(), []Checked{{Target: targets[0], Result: Result{Outcome: OK, Attempts: 1}}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(bg, 300*time.Millisecond)
	defer cancel()
	j.Run(ctx)
}

func TestJobSkipsARunWhileAnotherCheckHoldsTheLock(t *testing.T) {
	e := newDB(t)
	j := testJob(e, func(context.Context, string) Result {
		t.Error("probed while another check held the lock")
		return Result{Outcome: OK}
	})
	unlock, err := NewStore(e.owner).Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if !j.runOnce(bg) {
		t.Fatal("a skipped run is reported as a failure: the job would retry soon")
	}
	if j.lastRun.IsZero() {
		t.Fatal("a skipped run is not remembered: the job would retry at once")
	}
	if _, ok := e.status(e.ids[0]); ok {
		t.Fatal("a skipped run recorded results")
	}
}

// A tracker removed while Record runs is skipped: Record waits for a removal
// in progress (which holds advisory.TrackersWrite, as `web tracker remove`
// does) instead of failing the whole run on the foreign key.
func TestRecordSkipsATrackerRemovedDuringTheTransaction(t *testing.T) {
	e := newDB(t)
	s := NewStore(e.runtime)
	targets, err := s.Targets(bg)
	if err != nil {
		t.Fatal(err)
	}
	var all []Checked
	for _, tg := range targets {
		all = append(all, Checked{Target: tg, Result: Result{Outcome: OK, Attempts: 1}})
	}
	if err := s.Record(bg, time.Now(), all); err != nil {
		t.Fatal(err)
	}
	tx, err := e.owner.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg) }()
	if _, err := tx.Exec(bg, `SELECT pg_advisory_xact_lock($1)`, advisory.TrackersWrite); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(bg, `DELETE FROM magnetico_web.trackers WHERE id = $1`, e.ids[1]); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Record(bg, time.Now(), all) }()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Record did not wait for the removal in progress: %v", err)
	default:
	}
	if err := tx.Commit(bg); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("Record failed after a concurrent removal: %v", err)
	}
	if _, ok := e.status(e.ids[1]); ok {
		t.Fatal("the removed tracker has a status row")
	}
	for _, id := range []int64{e.ids[0], e.ids[2]} {
		if _, ok := e.status(id); !ok {
			t.Fatalf("tracker %d lost its result", id)
		}
	}
}

// A run that probed but could not store its results still counts for the
// schedule: the trackers are not probed again every retryDelay while the
// database refuses the writes.
func TestJobCountsARunWhoseResultsCouldNotBeStored(t *testing.T) {
	e := newDB(t)
	var probes atomic.Int32
	j := testJob(e, func(context.Context, string) Result {
		probes.Add(1)
		return Result{Outcome: Timeout, Detail: "no reply"}
	})
	e.exec(`REVOKE INSERT, UPDATE ON magnetico_web.tracker_status FROM ` + pgtest.QuoteIdent(e.role))
	if j.runOnce(bg) {
		t.Fatal("a run whose results were not stored is reported as recorded")
	}
	if n := probes.Load(); n != 3 {
		t.Fatalf("%d probes for 3 trackers", n)
	}
	if d, err := j.untilDue(bg); err != nil || d < 59*time.Minute {
		t.Fatalf("after a probed run the next one is due in %v (%v), not an interval later", d, err)
	}
}

// Each kind of failure is one warning while it repeats (then debug lines);
// a different failure is a new warning, and a recovery ends it.
func TestJobLogsEachFailureOnce(t *testing.T) {
	var buf bytes.Buffer
	j := &Job{log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	boom := errors.New("boom")
	j.fail(readFailed, boom)
	j.fail(readFailed, boom)
	j.recovered() // the read works again
	j.fail("tracker check could not start", boom)
	j.fail("tracker check could not start", boom)
	j.fail(readFailed, boom)
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		f := strings.Fields(l)
		if len(f) < 3 {
			t.Fatalf("log line %q", l)
		}
		got = append(got, strings.TrimPrefix(f[1], "level=")+" "+strings.SplitN(l, "msg=", 2)[1])
	}
	want := []string{
		`WARN "reading the newest tracker check failed" error_type=error`,
		`DEBUG "reading the newest tracker check failed" error_type=error`,
		`INFO "tracker check recovered"`,
		`WARN "tracker check could not start" error_type=error`,
		`DEBUG "tracker check could not start" error_type=error`,
		`WARN "reading the newest tracker check failed" error_type=error`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("log:\n%s", strings.Join(got, "\n"))
	}
}

// A zero or negative interval would make Run loop without pausing: it must
// log a warning and return without touching the store or probing.
func TestJobRunWithoutPositiveIntervalDoesNothing(t *testing.T) {
	for _, interval := range []time.Duration{0, -time.Minute} {
		var buf bytes.Buffer
		j := &Job{ // no store and no runner: any attempt to check would panic
			interval: interval, first: time.Millisecond, now: time.Now,
			jitter: func(d time.Duration) time.Duration { return d },
			log:    slog.New(slog.NewTextHandler(&buf, nil)),
		}
		done := make(chan struct{})
		go func() { j.Run(t.Context()); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("interval %v: Run did not return", interval)
		}
		if got := buf.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "not scheduled") {
			t.Errorf("interval %v: log %q", interval, got)
		}
	}
}
