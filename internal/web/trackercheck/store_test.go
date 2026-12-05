package trackercheck

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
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

// lockAndRecord records results as a run does: under the run lock, on its
// session.
func lockAndRecord(s *Store, at time.Time, results []Checked) error {
	lock, err := s.Lock(bg)
	if err != nil {
		return err
	}
	defer lock.Release()
	return lock.Record(bg, at, results)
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
	if _, ok, err := s.OldestCheck(bg); ok || err != nil {
		t.Fatalf("oldest check on an empty table: %v %v", ok, err)
	}
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	run := func(at time.Time, outcomes ...Outcome) {
		t.Helper()
		var res []Checked
		for i, o := range outcomes {
			res = append(res, Checked{Target: targets[i], Result: Result{Outcome: o, Latency: 42 * time.Millisecond, Detail: string(o), Attempts: 2}})
		}
		if err := lockAndRecord(s, at, res); err != nil {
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
	if oldest, ok, err := s.OldestCheck(bg); !ok || err != nil || !oldest.Equal(t1.Add(24*time.Hour)) {
		t.Fatalf("oldest check %v %v %v", oldest, ok, err)
	}

	// A result without latency or detail stores NULLs.
	if err := lockAndRecord(s, t1, []Checked{{Target: targets[0], Result: Result{Outcome: Timeout, Attempts: 1}}}); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.status(e.ids[0]); r.latency != nil || r.detail != nil || r.failures != 3 {
		t.Fatalf("row without latency or detail %+v", r)
	}

	// A latency under 1 ms is stored as 1 ms, not 0.
	if err := lockAndRecord(s, t1, []Checked{{Target: targets[0], Result: Result{Outcome: OK, Latency: 300 * time.Microsecond, Attempts: 1}}}); err != nil {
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
	if err := lockAndRecord(s, time.Now(), all); err != nil {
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
	if err := lockAndRecord(s, time.Now(), all); err != nil {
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
	lock, err := s.Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(bg); !errors.Is(err, ErrBusy) {
		t.Fatalf("second lock: %v", err)
	}
	lock.Release()
	again, err := s.Lock(bg)
	if err != nil {
		t.Fatalf("lock after unlock: %v", err)
	}
	again.Release()
}

func testJob(e *dbEnv, probe func(context.Context, string) Result) *Job {
	return &Job{
		store: NewStore(e.runtime), runner: &Runner{Probe: probe, Attempts: 1}, interval: time.Hour, first: 10 * time.Millisecond,
		log: slog.New(slog.DiscardHandler), now: time.Now, jitter: func(d time.Duration) time.Duration { return d }, offset: time.Hour,
	}
}

func TestJobSchedulesFromTheLastFullCheck(t *testing.T) {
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
		if err := lockAndRecord(j.store, at, []Checked{{Target: targets[i], Result: Result{Outcome: OK, Attempts: 1}}}); err != nil {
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
	// A later check of one tracker does not move the schedule of the others.
	record(1, time.Now().Add(-20*time.Minute))
	record(1, time.Now())
	if d := due(); d < 39*time.Minute || d > 40*time.Minute {
		t.Fatalf("a check of one tracker moved the schedule: due in %v", d)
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
	if err := lockAndRecord(j.store, time.Now(), []Checked{{Target: targets[0], Result: Result{Outcome: OK, Attempts: 1}}}); err != nil {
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
	lock, err := NewStore(e.owner).Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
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
	if err := lockAndRecord(s, time.Now(), all); err != nil {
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
	go func() { done <- lockAndRecord(s, time.Now(), all) }()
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

// killLockSession terminates the backend that holds the run lock, as a
// server restart, an administrator or a broken link would end it, and waits
// until it is gone: only then is the lock free. pg_locks is cluster-wide, and
// tests of other packages take the same lock in their own databases.
func (e *dbEnv) killLockSession() {
	e.t.Helper()
	var n int
	if err := e.owner.QueryRow(bg, `SELECT count(*) FILTER (WHERE pg_terminate_backend(pid, 10000)) FROM pg_locks
WHERE database = (SELECT oid FROM pg_database WHERE datname = current_database())
AND locktype = 'advisory' AND granted AND objsubid = 1 AND ((classid::bigint << 32) | objid::bigint) = $1`,
		advisory.TrackerCheck).Scan(&n); err != nil || n != 1 {
		e.t.Fatalf("terminated %d lock sessions: %v", n, err)
	}
}

// A run lock whose session ends ends the run's context with ErrLockLost,
// refuses to record, and leaves the lock free for another check.
func TestLockLossEndsTheRun(t *testing.T) {
	e := newDB(t)
	s := NewStore(e.runtime)
	s.lockCheck = 20 * time.Millisecond
	targets, err := s.Targets(bg)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := s.Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	e.killLockSession()
	select {
	case <-lock.Context().Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the lost lock was not noticed")
	}
	if !errors.Is(context.Cause(lock.Context()), ErrLockLost) || !lock.Lost() {
		t.Fatalf("cause %v", context.Cause(lock.Context()))
	}
	if err := lock.Record(bg, time.Now(), []Checked{{Target: targets[0], Result: Result{Outcome: OK, Attempts: 1}}}); !errors.Is(err, ErrLockLost) {
		t.Fatalf("Record after the loss: %v", err)
	}
	if _, ok := e.status(e.ids[0]); ok {
		t.Fatal("recorded after the lock was lost")
	}
	other, err := NewStore(e.runtime).Lock(bg)
	if err != nil {
		t.Fatalf("the lost lock is not free: %v", err)
	}
	other.Release()
}

// A scheduled run whose lock session ends records nothing: whether the loss
// is noticed during the probes (the run is cancelled) or only when the
// results are written (the ended session cannot start the write; the log
// cannot tell that apart from a loss during COMMIT, so it says the outcome
// is unknown).
func TestJobRecordsNothingAfterLosingTheLock(t *testing.T) {
	for _, tc := range []struct {
		name  string
		check time.Duration
		log   string
	}{
		{"noticed while probing", 20 * time.Millisecond, "was lost; nothing was recorded"},
		{"noticed when recording", time.Hour, "was lost while storing the results; they may or may not have been stored"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDB(t)
			var killed atomic.Bool
			j := testJob(e, func(ctx context.Context, _ string) Result {
				if killed.CompareAndSwap(false, true) {
					e.killLockSession()
				}
				if tc.check < time.Hour {
					<-ctx.Done() // the run is cancelled once the loss is noticed
				}
				return Result{Outcome: OK}
			})
			j.store.lockCheck = tc.check
			var buf bytes.Buffer
			j.log = slog.New(slog.NewTextHandler(&buf, nil))
			if j.runOnce(bg) {
				t.Fatal("a run that lost its lock is reported as recorded")
			}
			var n int
			if err := e.owner.QueryRow(bg, `SELECT count(*) FROM magnetico_web.tracker_status`).Scan(&n); err != nil || n != 0 {
				t.Fatalf("%d rows recorded after the lock was lost (%v)", n, err)
			}
			if !strings.Contains(buf.String(), tc.log) {
				t.Errorf("log %q", buf.String())
			}
			if j.lastRun.IsZero() {
				t.Error("a run that probed does not count for the schedule")
			}
		})
	}
}

// The due time is read again under the lock: a check recorded between the
// schedule read and the lock (another instance, `web tracker check`) makes
// the run unnecessary.
func TestJobRechecksTheScheduleUnderTheLock(t *testing.T) {
	e := newDB(t)
	j := testJob(e, func(context.Context, string) Result {
		t.Error("probed although a check finished before the lock was taken")
		return Result{Outcome: OK}
	})
	if d, err := j.untilDue(bg); err != nil || d > 0 {
		t.Fatalf("never checked: due in %v (%v)", d, err)
	}
	// Another check finishes now, after the schedule read above.
	targets, _ := j.store.Targets(bg)
	if err := lockAndRecord(NewStore(e.owner), time.Now(), []Checked{{Target: targets[0], Result: Result{Outcome: Timeout, Attempts: 1}}}); err != nil {
		t.Fatal(err)
	}
	if !j.runOnce(bg) {
		t.Fatal("a run that is no longer due is reported as a failure: the job would retry soon")
	}
	if r, _ := e.status(e.ids[0]); r.outcome != "timeout" || r.failures != 1 {
		t.Fatalf("the other check's result was overwritten: %+v", r)
	}
}

// frozenProxy forwards TCP connections to target until frozen; then it holds
// every byte, like a PostgreSQL server that stopped answering on an open
// connection.
type frozenProxy struct {
	addr   string
	frozen atomic.Bool
}

func newFrozenProxy(t *testing.T, target string) *frozenProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &frozenProxy{addr: ln.Addr().String()}
	done := make(chan struct{})
	var conns []net.Conn
	var mu sync.Mutex
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	pipe := func(dst, src net.Conn) {
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			for p.frozen.Load() {
				select {
				case <-done:
					return
				case <-time.After(10 * time.Millisecond):
				}
			}
			if n > 0 {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			mu.Lock()
			conns = append(conns, c, up)
			mu.Unlock()
			go pipe(up, c)
			go pipe(c, up)
		}
	}()
	return p
}

// Release returns within the web service's 5 s background stop budget even
// when PostgreSQL stops answering on the lock's connection: with a session
// check in progress, and with the unlock itself unanswered.
func TestReleaseIsBoundedWhenTheServerDoesNotAnswer(t *testing.T) {
	e := newDB(t)
	for _, tc := range []struct {
		name  string
		check time.Duration
	}{{"session check in progress", 20 * time.Millisecond}, {"unlock unanswered", time.Hour}} {
		t.Run(tc.name, func(t *testing.T) {
			// Each case has its own proxy: the frozen session of the previous
			// one still holds the lock on the server.
			cfg := e.owner.Config().Copy()
			proxy := newFrozenProxy(t, net.JoinHostPort(cfg.ConnConfig.Host, strconv.Itoa(int(cfg.ConnConfig.Port))))
			host, port, _ := net.SplitHostPort(proxy.addr)
			p, _ := strconv.Atoi(port)
			cfg.ConnConfig.Host, cfg.ConnConfig.Port, cfg.ConnConfig.Fallbacks = host, uint16(p), nil //nolint:gosec // G115: a listener's port
			pool, err := pgxpool.NewWithConfig(bg, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.Close)
			s := NewStore(pool)
			s.lockCheck = tc.check
			lock, err := s.Lock(bg)
			if err != nil {
				t.Fatal(err)
			}
			proxy.frozen.Store(true)
			time.Sleep(100 * time.Millisecond) // with checks every 20 ms, one now waits for an answer
			start := time.Now()
			done := make(chan struct{})
			go func() { lock.Release(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Release does not return while the server does not answer")
			}
			if d := time.Since(start); d > releaseTimeout+time.Second {
				t.Fatalf("Release took %v; the background stop budget is 5 s", d)
			}
		})
	}
}
