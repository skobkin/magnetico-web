package schemamig

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// withApp sets the application name of a DSN so a test can find the runner's
// backends in pg_stat_activity.
func withApp(t *testing.T, dsn, app string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("application_name", app)
	u.RawQuery = q.Encode()
	return u.String()
}

func backends(t *testing.T, dsn, app string) int {
	t.Helper()
	var n int
	if err := connect(t, dsn).QueryRow(context.Background(),
		`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1`, app).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// requireReleased checks, from another session, that no session holds the
// schema migration lock and that no backend of the runner is left.
func requireReleased(t *testing.T, dsn, app string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		h, b := advisoryHolders(t, dsn, schemaLockKey), backends(t, dsn, app)
		if h == 0 && b == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the run: %d holders of SchemaMigrate, %d backends of %s", h, b, app)
		}
		time.Sleep(20 * time.Millisecond) // a terminated backend exits asynchronously
	}
	// A new run acquires the lock at once.
	o := opts(&lineLog{})
	o.Wait = 2 * time.Second
	o.Create = true
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, o); err != nil &&
		!errors.Is(err, ErrUnknownMigration) {
		t.Fatalf("a new run after release: %v", err)
	}
}

func createSynth(t *testing.T, dsn string) {
	t.Helper()
	o := opts(&lineLog{})
	o.Create = true
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, o); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentRunsApplyEachMigrationOnce(t *testing.T) {
	dsn := testDB(t)
	createSynth(t, dsn)
	const n = 6
	app := "synth-concurrency"
	var ups atomic.Int32
	// The first (and only) execution of Up waits until every runner has its
	// lock connection open, so all the others are waiting on the lock.
	m2 := Def{ID: synthM2, Description: "add t2", DataLoss: "drops synth.t2", Down: SQL(`DROP TABLE synth.t2`),
		Up: Func(func(ctx context.Context, tx pgx.Tx) error {
			ups.Add(1)
			for {
				var k int
				if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = $1`, app).Scan(&k); err != nil {
					return err
				}
				if k >= n {
					break
				}
				if _, err := tx.Exec(ctx, `SELECT pg_sleep(0.01)`); err != nil {
					return err
				}
			}
			_, err := tx.Exec(ctx, `CREATE TABLE synth.t2 (id integer PRIMARY KEY)`)
			return err
		})}
	set := synthSet(t, []Def{synthBaseline(), m2}, nil)
	var wg sync.WaitGroup
	results := make([]Result, n)
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = Migrate(context.Background(), withApp(t, dsn, app), []*Set{set}, opts(&lineLog{}))
		}()
	}
	wg.Wait()
	applied := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("runner %d: %v", i, errs[i])
		}
		applied += len(results[i].Schemas[0].Applied)
	}
	if applied != 1 || ups.Load() != 1 {
		t.Fatalf("applied %d times, Up ran %d times", applied, ups.Load())
	}
	if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase+","+synthM2 {
		t.Fatalf("history %s", got)
	}
	requireReleased(t, dsn, app)
}

func TestLockIsReleasedOnEveryPath(t *testing.T) {
	block := func(sql string) Def {
		return Def{ID: synthM2, Description: "blocks", Up: SQL(sql), Down: SQL(`SELECT 1`), DataLoss: "none"}
	}

	t.Run("success", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		if _, err := Migrate(context.Background(), withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)}, opts(&lineLog{})); err != nil {
			t.Fatal(err)
		}
		requireReleased(t, dsn, "r")
	})
	t.Run("failing migration", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		if _, err := Migrate(context.Background(), withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), block(`SELECT 1/0`)}, nil)}, opts(&lineLog{})); err == nil {
			t.Fatal("expected a failure")
		}
		requireReleased(t, dsn, "r")
	})
	t.Run("panic in Up", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		m := Def{ID: synthM2, Description: "panics", Down: SQL(`SELECT 1`), DataLoss: "none",
			Up: Func(func(context.Context, pgx.Tx) error { panic("boom") })}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("the panic did not propagate")
				}
			}()
			_, _ = Migrate(context.Background(), withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), m}, nil)}, opts(&lineLog{}))
		}()
		requireReleased(t, dsn, "r")
		if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase {
			t.Fatalf("history %s", got)
		}
	})
	t.Run("cancelled while waiting", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		holder := connect(t, dsn)
		exec(t, holder, `SELECT pg_advisory_lock(7881644658832750193)`)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := Migrate(ctx, withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)}, opts(&lineLog{}))
			done <- err
		}()
		for backends(t, dsn, "r") == 0 {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("err %v", err)
		}
		exec(t, holder, `SELECT pg_advisory_unlock(7881644658832750193)`)
		requireReleased(t, dsn, "r")
	})
	t.Run("cancelled during a migration", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := Migrate(ctx, withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), block(`SELECT pg_sleep(60)`)}, nil)}, opts(&lineLog{}))
			done <- err
		}()
		waitForQuery(t, dsn, "r", "pg_sleep")
		cancel()
		if err := <-done; err == nil {
			t.Fatal("expected an error")
		}
		requireReleased(t, dsn, "r")
	})
	t.Run("cancelled after the last migration", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		ctx, cancel := context.WithCancel(context.Background())
		m := Def{ID: synthM2, Description: "cancels its run", Down: SQL(`SELECT 1`), DataLoss: "none",
			Up: Func(func(context.Context, pgx.Tx) error { cancel(); return nil })}
		_, err := Migrate(ctx, withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), m}, nil)}, opts(&lineLog{}))
		if err == nil {
			t.Log("the COMMIT won the race with the cancellation")
		}
		requireReleased(t, dsn, "r")
	})
	t.Run("lock session terminated", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		done := make(chan error, 1)
		go func() {
			_, err := Migrate(context.Background(), withApp(t, dsn, "r"), []*Set{synthSet(t, []Def{synthBaseline(), block(`SELECT pg_sleep(60)`)}, nil)}, opts(&lineLog{}))
			done <- err
		}()
		waitForQuery(t, dsn, "r", "pg_sleep")
		exec(t, connect(t, dsn), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'r'`)
		if err := <-done; err == nil {
			t.Fatal("expected an error")
		}
		requireReleased(t, dsn, "r")
		if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase {
			t.Fatalf("history %s", got)
		}
	})
}

func waitForQuery(t *testing.T, dsn, app, fragment string) {
	t.Helper()
	conn := connect(t, dsn)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND application_name = $1 AND state = 'active' AND query LIKE '%' || $2 || '%'`, app, fragment).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no backend of %s ran %q", app, fragment)
}

func TestLockWaitIsBoundedAndNamesTheHolder(t *testing.T) {
	dsn := testDB(t)
	createSynth(t, dsn)
	// The same key held in another database of the cluster is a different lock
	// (advisory locks are per database) and must not be named.
	elsewhere := connect(t, withApp(t, testDB(t), "elsewhere"))
	exec(t, elsewhere, `SELECT pg_advisory_lock(7881644658832750193)`)
	holder := connect(t, withApp(t, dsn, "the-holder"))
	exec(t, holder, `SELECT pg_advisory_lock(7881644658832750193)`)
	old := lockReportAfter
	lockReportAfter = 100 * time.Millisecond
	t.Cleanup(func() { lockReportAfter = old })
	l := &lineLog{}
	o := opts(l)
	o.Wait = 600 * time.Millisecond
	_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)}, o)
	if !errors.Is(err, ErrLockWait) || !strings.Contains(err.Error(), "the-holder") {
		t.Fatalf("err %v", err)
	}
	l.has(t, "schema migration: waiting for the schema migration lock (held by pid ")
	l.has(t, "application the-holder")
	l.lacks(t, "elsewhere")
}

func TestLockTimeoutIsRetriedThenFails(t *testing.T) {
	dsn := testDB(t)
	createSynth(t, dsn)
	blocker := connect(t, dsn)
	exec(t, blocker, `BEGIN`, `LOCK TABLE synth.items IN ACCESS EXCLUSIVE MODE`)
	l := &lineLog{}
	o := opts(l)
	o.LockTimeout = 100 * time.Millisecond
	_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM3Def()}, nil)}, o)
	if err == nil || !strings.Contains(err.Error(), "55P03") || !strings.Contains(err.Error(), "retried 3 times") {
		t.Fatalf("err %v", err)
	}
	l.has(t, "[failed] "+synthM3)
	exec(t, blocker, `ROLLBACK`)
	if got := strings.Join(history(t, blocker), ","); got != synthBase {
		t.Fatalf("history %s", got)
	}
	// Without the blocker the same run succeeds.
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM3Def()}, nil)}, o); err != nil {
		t.Fatal(err)
	}
}

func TestRunLockedSchemaIsPostponedWhileALegacyOperationRuns(t *testing.T) {
	dsn := testDB(t)
	createSynth(t, dsn)
	legacy := connect(t, dsn)
	exec(t, legacy, `SELECT pg_advisory_lock(4048864026886105453)`)
	conn := connect(t, dsn)
	before := writeCounters(t, conn, legacy)
	l := &lineLog{}
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil, runLocked())
	_, err := Migrate(context.Background(), dsn, []*Set{set}, opts(l))
	if !errors.Is(err, ErrLegacyOperationRunning) {
		t.Fatalf("err %v", err)
	}
	if after := writeCounters(t, conn, legacy); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	l.has(t, "schema migration synth: a legacy data migration operation is running on this database; the schema migration is postponed")

	// Nothing to write: the legacy operation does not get in the way.
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil, runLocked())}, opts(&lineLog{})); err != nil {
		t.Fatalf("an up-to-date schema must not need the run lock: %v", err)
	}
	exec(t, legacy, `SELECT pg_advisory_unlock(4048864026886105453)`)
	if _, err := Migrate(context.Background(), dsn, []*Set{set}, opts(&lineLog{})); err != nil {
		t.Fatal(err)
	}
	if n := advisoryHolders(t, dsn, runLockKey); n != 0 {
		t.Fatalf("MigrationRun still held by %d sessions", n)
	}
}

func TestRunLockConnectionIsUsedAndKept(t *testing.T) {
	dsn := testDB(t)
	createSynth(t, dsn)
	legacy := connect(t, dsn)
	var legacyPID int32
	if err := legacy.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&legacyPID); err != nil {
		t.Fatal(err)
	}
	// Without MigrationRun the connection is refused as a programming error.
	o := opts(&lineLog{})
	o.RunLock = legacy
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil, runLocked())}, o); err == nil ||
		!strings.Contains(err.Error(), "does not hold MigrationRun") {
		t.Fatalf("err %v", err)
	}
	exec(t, legacy, `SELECT pg_advisory_lock(4048864026886105453)`)
	var holders, ranOn int32
	m2 := Def{ID: synthM2, Description: "observes the locks", DataLoss: "none", Down: SQL(`SELECT 1`),
		Up: Func(func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted AND objsubid = 1
AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) AND classid = (4048864026886105453::bigint >> 32)::oid AND objid = (4048864026886105453::bigint & 4294967295)::oid), pg_backend_pid()`).Scan(&holders, &ranOn)
		})}
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), m2}, nil, runLocked())}, o); err != nil {
		t.Fatal(err)
	}
	if holders != 1 || ranOn != legacyPID {
		t.Fatalf("MigrationRun holders %d, migration ran on pid %d (legacy %d)", holders, ranOn, legacyPID)
	}
	// The legacy command keeps its connection and MigrationRun; SchemaMigrate is released.
	var keeps bool
	if err := legacy.QueryRow(context.Background(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid()
AND classid = (4048864026886105453::bigint >> 32)::oid AND objid = (4048864026886105453::bigint & 4294967295)::oid)`).Scan(&keeps); err != nil || !keeps {
		t.Fatalf("MigrationRun kept: %v %v", keeps, err)
	}
	if n := advisoryHolders(t, dsn, schemaLockKey); n != 0 {
		t.Fatalf("SchemaMigrate held by %d", n)
	}
}

// Concurrent runners of a run-locked schema (several ingest instances,
// concurrent schema initialisations) wait for each other on SchemaMigrate:
// none mistakes another runner's MigrationRun for a legacy operation.
func TestConcurrentRunsOfARunLockedSchemaAllSucceed(t *testing.T) {
	dsn := testDB(t)
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil, runLocked())
	const n = 4
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			o := opts(&lineLog{})
			o.Create = true
			_, errs[i] = Migrate(context.Background(), dsn, []*Set{set}, o)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("runner %d: %v", i, err)
		}
	}
	if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase+","+synthM2 {
		t.Fatalf("history %s", got)
	}
}

// A legacy command's borrowed run-lock connection: a failure to release
// SchemaMigrate, a lost lock or a lost connection is returned to the caller
// (which then aborts), never ignored.
func TestBorrowedRunLockConnectionFailuresAreReturned(t *testing.T) {
	unlockIn := func(key int64) Def {
		return Def{ID: synthM2, Description: "loses a lock", DataLoss: "none", Down: SQL(`SELECT 1`),
			Up: Func(func(ctx context.Context, tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `SELECT pg_advisory_unlock($1)`, key)
				return err
			})}
	}
	legacyConn := func(t *testing.T, dsn string) *pgx.Conn {
		t.Helper()
		c := connect(t, dsn)
		exec(t, c, `SELECT pg_advisory_lock(4048864026886105453)`)
		return c
	}
	t.Run("SchemaMigrate lost during the run", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		o := opts(&lineLog{})
		o.RunLock = legacyConn(t, dsn)
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), unlockIn(schemaLockKey)}, nil, runLocked())}, o)
		if !errors.Is(err, ErrLockLost) || !strings.Contains(err.Error(), "SchemaMigrate was no longer held") {
			t.Fatalf("err %v", err)
		}
		if _, ok := Controlled(err); !ok {
			t.Fatalf("not controlled: %v", err)
		}
	})
	t.Run("MigrationRun lost during the run", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		o := opts(&lineLog{})
		o.RunLock = legacyConn(t, dsn)
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), unlockIn(runLockKey)}, nil, runLocked())}, o)
		if !errors.Is(err, ErrLockLost) || !strings.Contains(err.Error(), "the run-lock connection no longer holds MigrationRun") {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("connection lost while unlocking", func(t *testing.T) {
		dsn := testDB(t)
		createSynth(t, dsn)
		proxied := startCommitProxy(t, dsn, cutAtMarker, "pg_advisory_unlock")
		o := opts(&lineLog{})
		o.RunLock = legacyConn(t, proxied)
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil, runLocked())}, o)
		if !errors.Is(err, ErrLockLost) || !strings.Contains(err.Error(), "unlocking SchemaMigrate failed") {
			t.Fatalf("err %v", err)
		}
		// The migration itself committed before the cut; the server released
		// every lock of the lost session.
		if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase+","+synthM2 {
			t.Fatalf("history %s", got)
		}
		waitNoHolders(t, dsn, schemaLockKey)
	})
}

// waitNoHolders waits until the server has ended a cut session's locks.
func waitNoHolders(t *testing.T, dsn string, key int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for advisoryHolders(t, dsn, key) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("key %d still held", key)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// RunLockedCheck runs on the lock connection while the runner holds the
// MigrationRun it took, before the first write to a run-locked schema; its
// refusal writes nothing. It is not run when nothing needs writing.
func TestRunLockedCheckRunsUnderMigrationRunBeforeAnyWrite(t *testing.T) {
	dsn := testDB(t)
	createSynth(t, dsn)
	refusal := errors.New("an import started meanwhile")
	var calls int
	var heldRun bool
	o := opts(&lineLog{})
	o.RunLockedCheck = func(ctx context.Context, q Querier) error {
		calls++
		err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid() AND granted
AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid)`, runLockKey).Scan(&heldRun)
		if err != nil {
			return err
		}
		return refusal
	}
	conn := connect(t, dsn)
	before := writeCounters(t, conn)
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil, runLocked())
	if _, err := Migrate(context.Background(), dsn, []*Set{set}, o); !errors.Is(err, refusal) {
		t.Fatalf("err %v", err)
	}
	if calls != 1 || !heldRun {
		t.Fatalf("calls %d, MigrationRun held during the check: %v", calls, heldRun)
	}
	if after := writeCounters(t, conn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	if n := advisoryHolders(t, dsn, runLockKey); n != 0 {
		t.Fatalf("MigrationRun still held by %d", n)
	}

	// Up to date: no write, no run lock, no check.
	calls = 0
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil, runLocked())}, o); err != nil || calls != 0 {
		t.Fatalf("up to date: %v, calls %d", err, calls)
	}
	// A schema that is not run-locked is not checked.
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)}, o); err != nil || calls != 0 {
		t.Fatalf("not run-locked: %v, calls %d", err, calls)
	}
}
