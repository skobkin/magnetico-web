package telemetry

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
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
