package telemetry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/persistence"
)

// roleDSN creates a login role with the given grants and returns its DSN.
func (e *tenv) roleDSN(grants ...string) string {
	e.t.Helper()
	role := "tel_" + pgtest.RandomSuffix()
	e.exec(`CREATE ROLE ` + pgtest.QuoteIdent(role) + ` LOGIN`)
	for _, g := range grants {
		e.exec(strings.ReplaceAll(g, "$ROLE", pgtest.QuoteIdent(role)))
	}
	cl := pgtest.IntegrationCluster(e.t)
	e.t.Cleanup(func() {
		if c, err := pgx.Connect(bg, e.dsn); err == nil {
			_, _ = c.Exec(bg, `DROP OWNED BY `+pgtest.QuoteIdent(role))
			c.Close(bg)
		}
		if c, err := pgx.Connect(bg, cl.AdminDSN); err == nil {
			_, _ = c.Exec(bg, `DROP ROLE IF EXISTS `+pgtest.QuoteIdent(role))
			c.Close(bg)
		}
	})
	u, err := url.Parse(e.dsn)
	if err != nil {
		e.t.Fatal(err)
	}
	u.User = url.User(role)
	return u.String()
}

func tables(g opstats.Group) string {
	var out []string
	for _, n := range opstats.GroupTableNames(g) {
		out = append(out, "magnetico_stats."+n)
	}
	return strings.Join(out, ", ")
}

// Readiness isolation (spec §6.8): a missing telemetry privilege disables
// only telemetry; a missing statistics privilege leaves telemetry working.
func TestReadinessIsolation(t *testing.T) {
	e := newTEnv(t)
	base := []string{`GRANT USAGE ON SCHEMA magnetico_stats TO $ROLE`, `GRANT SELECT ON magnetico_stats.schema_migrations TO $ROLE`}

	statsOnly := newStore(t, e.roleDSN(append(base, `GRANT SELECT, INSERT, UPDATE, DELETE ON `+tables(opstats.GroupStatistics)+` TO $ROLE`)...))
	if _, err := statsOnly.Submit(bg, crawlerA, rep(wire.NewSessionID(), 1, 1000, 1)); !isUnavailable(err, RetryConfigured) ||
		!strings.Contains(err.Error(), "telemetry privileges") {
		t.Fatalf("telemetry privileges missing: %v", err)
	}
	// The statistics writer's own check is complete for that role.
	pool, err := pgxpool.New(bg, e.roleDSN(append(base, `GRANT SELECT, INSERT, UPDATE, DELETE ON `+tables(opstats.GroupStatistics)+` TO $ROLE`)...))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if m, err := opstats.MissingPrivileges(bg, pool, opstats.RoleIngest, opstats.GroupStatistics); err != nil || len(m) != 0 {
		t.Fatalf("the statistics would be disabled: %v %v", m, err)
	}

	// The status check reads the version marker: SELECT on it is part of the
	// telemetry group; the statistics tables have no write privilege.
	telOnly := newStore(t, e.roleDSN(append(base, `GRANT SELECT ON magnetico_stats.stats_version TO $ROLE`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON `+tables(opstats.GroupTelemetry)+` TO $ROLE`)...))
	if got, err := telOnly.Submit(bg, crawlerA, rep(wire.NewSessionID(), 1, 1000, 1)); err != nil || got != Stored {
		t.Fatalf("statistics privileges missing: %q %v", got, err)
	}
}

// A failing telemetry store backs off (telemetry_unavailable, transient) and
// recovers; it does not touch the statistics.
func TestStoreFailureBackoff(t *testing.T) {
	e := newTEnv(t)
	now := time.Unix(2_000_000, 0)
	e.s.opt.Now = func() time.Time { return now }
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1), Stored)
	// Break the store: a CHECK refuses every series row.
	e.exec(`ALTER TABLE magnetico_stats.crawler_telemetry_minute ADD CONSTRAINT broken CHECK (reports < 0) NOT VALID`)
	if _, err := e.submit("00000000-0000-4000-8000-0000000000b1", rep(wire.NewSessionID(), 1, 1000, 1)); !errors.Is(err, ErrStorage) {
		t.Fatalf("broken store: %v", err)
	}
	if _, err := e.submit("00000000-0000-4000-8000-0000000000b2", rep(wire.NewSessionID(), 1, 1000, 1)); !isUnavailable(err, RetryTransient) {
		t.Fatalf("during the backoff: %v", err)
	}
	if e.count("crawler_telemetry_state") != 1 {
		t.Fatal("a failed transaction left a row")
	}
	e.exec(`ALTER TABLE magnetico_stats.crawler_telemetry_minute DROP CONSTRAINT broken`)
	now = now.Add(backoffMin + time.Second)
	if _, err := e.submit("00000000-0000-4000-8000-0000000000b3", rep(wire.NewSessionID(), 1, 1000, 1)); err != nil {
		t.Fatalf("after the backoff: %v", err)
	}
}

// A pending telemetry migration disables telemetry (and, per #73, the whole
// statistics schema is not up).
func TestPendingMigrationDisablesTelemetry(t *testing.T) {
	e := newTEnv(t)
	e.exec(`DELETE FROM magnetico_stats.schema_migrations WHERE id LIKE '%__add_crawler_telemetry'`)
	for _, n := range opstats.GroupTableNames(opstats.GroupTelemetry) {
		e.exec(`DROP TABLE magnetico_stats.` + n)
	}
	if _, err := e.submit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1)); !isUnavailable(err, RetryConfigured) || !strings.Contains(err.Error(), "pending") {
		t.Fatalf("pending: %v", err)
	}
	if err := opstats.CheckSchema(bg, e.pool); !errors.Is(err, opstats.ErrSchemaPending) {
		t.Fatalf("the statistics schema is not up: %v", err)
	}
	// Absent schema.
	e.exec(`DROP SCHEMA magnetico_stats CASCADE`)
	s := newStore(t, e.dsn)
	if _, err := s.Submit(bg, crawlerA, rep(wire.NewSessionID(), 1, 1000, 1)); !isUnavailable(err, RetryConfigured) || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("absent: %v", err)
	}
}

// A readiness check the database does not answer is bounded: the report is
// refused as transient within ReadinessTimeout, the store enters its failure
// backoff (later reports are refused without waiting), and it recovers.
func TestReadinessCheckIsBounded(t *testing.T) {
	e := newTEnv(t)
	now := time.Unix(2_000_000, 0)
	e.s.opt.Now = func() time.Time { return now }
	lock, err := e.pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback(bg) }()
	if _, err := lock.Exec(bg, `LOCK TABLE magnetico_stats.schema_migrations IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	_, err = e.submit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1))
	if took := time.Since(begin); took > ReadinessTimeout+time.Second {
		t.Fatalf("the readiness check took %v, want about %v", took, ReadinessTimeout)
	}
	if !isUnavailable(err, RetryTransient) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("hung readiness check: %v", err)
	}
	// The reason shows that this one did not run the check again.
	if _, err := e.submit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1)); !isUnavailable(err, RetryTransient) || !strings.Contains(err.Error(), "backing off") {
		t.Fatalf("during the backoff: %v", err)
	}
	_ = lock.Rollback(bg)
	now = now.Add(backoffMin + time.Second)
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1), Stored)
}

// A report transaction interrupted by its client's cancellation is rolled
// back on a fresh deadline: no transaction stays open, nothing is stored, the
// store is not put in its backoff, and the next report is stored.
func TestCancelledReportLeavesNoTransaction(t *testing.T) {
	e := newTEnv(t)
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1), Stored) // readiness cached
	lock, err := e.pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.Exec(bg, `LOCK TABLE magnetico_stats.crawler_telemetry_minute IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(bg, 300*time.Millisecond)
	defer cancel()
	if _, err := e.s.Submit(ctx, crawlerA, rep(wire.NewSessionID(), 1, 1000, 1)); !errors.Is(err, ErrStorage) {
		t.Fatalf("cancelled report: %v", err)
	}
	_ = lock.Rollback(bg)
	// pgx ends the interrupted connection asynchronously (a cancel request,
	// then Terminate), and the server bounds an abandoned transaction itself
	// (idle_in_transaction_session_timeout): wait for the backend to go
	// instead of sampling it once, which raced with that cleanup. Only this
	// test's database counts (other packages run telemetry pools too).
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		n := e.int(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND application_name = 'magnetico-telemetry'
AND state LIKE 'idle in transaction%'`)
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d telemetry transactions left open", n)
		}
	}
	if n := e.count("crawler_telemetry_session"); n != 1 {
		t.Fatalf("%d session rows, want only the first report's", n)
	}
	e.mustSubmit(crawlerA, rep(wire.NewSessionID(), 1, 1000, 1), Stored)
}

// A readiness failure is logged with its class even when opstats.CheckSchema
// wraps it as "%w: %w" around persistence.ErrStorageIO, which errors.Unwrap
// cannot see through (review of #72).
func TestErrClassNamesTheCauseOfAWrappedError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: %w", persistence.ErrStorageIO, &pgconn.PgError{Code: "53300"}), "pg:53300"},
		{fmt.Errorf("%w: %w", persistence.ErrStorageIO, &net.OpError{Op: "dial", Err: errors.New("refused")}), "*net.OpError"},
		{fmt.Errorf("%w: %w", persistence.ErrStorageIO, context.DeadlineExceeded), "timeout"},
	} {
		if got := errClass(tc.err); got != tc.want {
			t.Errorf("errClass(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

// Housekeeping skips a pass only while the last readiness verdict names a
// configured cause (the schema not up, a privilege missing; spec §15 I13),
// never because a check failed transiently: that verdict would otherwise stop
// every pass until a report re-evaluates (review of #72).
func TestHousekeepingIsNotStoppedByATransientReadinessFailure(t *testing.T) {
	s := &Store{}
	if !s.lastKnownReady() {
		t.Fatal("before the first evaluation housekeeping must run")
	}
	s.checkedAt, s.readyErr = time.Now(), &UnavailableError{RetryAfter: RetryTransient, Reason: "the telemetry readiness check failed (pg:57P01)"}
	if !s.lastKnownReady() {
		t.Fatal("a transient readiness failure stopped housekeeping")
	}
	s.readyErr = &UnavailableError{RetryAfter: RetryConfigured, Reason: "the magnetico_stats schema has pending migrations"}
	if s.lastKnownReady() {
		t.Fatal("a configured cause must skip housekeeping")
	}
}

// Every telemetry session carries server-side bounds, so a transaction whose
// client vanished (pgx closes a cancelled connection instead of rolling back)
// cannot keep a crawler's lock row until TCP notices (review of #72).
func TestTelemetrySessionsAreBoundedOnTheServer(t *testing.T) {
	e := newTEnv(t)
	for _, p := range []*pgxpool.Pool{e.s.pool, e.s.hk} {
		for setting, want := range map[string]string{"statement_timeout": "5s", "idle_in_transaction_session_timeout": "5s"} {
			var got string
			if err := p.QueryRow(bg, `SELECT current_setting($1)`, setting).Scan(&got); err != nil || got != want {
				t.Fatalf("%s = %q (%v), want %q", setting, got, err, want)
			}
		}
	}
}

// A readiness check that fails transiently (here the database refuses the
// connection) is not cached as a verdict: the store backs off as after a
// timeout and asks again within seconds, instead of refusing every report
// for readinessTTL (spec §6.8; review of #72).
func TestTransientReadinessFailureIsNotCached(t *testing.T) {
	s, err := New(Options{DSN: "postgres://telemetry@127.0.0.1:1/none?sslmode=disable&connect_timeout=1", Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	var un *UnavailableError
	if err := s.ready(bg); !errors.As(err, &un) || un.RetryAfter != RetryTransient {
		t.Fatalf("ready = %v", err)
	}
	s.mu.Lock()
	cached, backoff := !s.checkedAt.IsZero(), s.backoff
	s.mu.Unlock()
	if cached || backoff.IsZero() {
		t.Fatalf("cached %v, backoff %v: a transient failure must back off, not be cached", cached, backoff)
	}
	if !s.lastKnownReady() {
		t.Fatal("a transient failure must not stop housekeeping")
	}
}
