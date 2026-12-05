package schemamig

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
)

func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

// The synthetic schema "synth" stands in for a real one: its baseline creates
// a version marker and one table, and its frozen "RC2 verifier" accepts exactly
// those two relations.
const (
	synthBase = "2026_11_28_161112__rc2_baseline_synth"
	synthM2   = "2026_12_01_090000__add_t2"
	synthM3   = "2026_12_02_090000__add_note"
	synthM4   = "2026_12_03_090000__add_t4"
)

var synthBaselineSQL = []string{
	`CREATE SCHEMA synth`,
	`CREATE TABLE synth.version (v integer PRIMARY KEY)`,
	`INSERT INTO synth.version VALUES (1)`,
	`CREATE TABLE synth.items (id integer PRIMARY KEY, name text NOT NULL)`,
}

func synthBaseline() Def {
	return Def{ID: synthBase, Description: "0.8.0-rc2 baseline of the synth schema", Up: SQL(synthBaselineSQL...),
		Down: Irreversible("the RC2 baseline is the oldest supported structure")}
}

func synthM2Def() Def {
	return Def{ID: synthM2, Description: "add t2", Up: SQL(`CREATE TABLE synth.t2 (id integer PRIMARY KEY)`),
		Down: SQL(`DROP TABLE synth.t2`), DataLoss: "drops synth.t2"}
}

func synthM3Def() Def {
	return Def{ID: synthM3, Description: "add items.note", Up: SQL(`ALTER TABLE synth.items ADD COLUMN note text`),
		Down: SQL(`ALTER TABLE synth.items DROP COLUMN note`), DataLoss: "drops items.note"}
}

func synthM4Def() Def {
	return Def{ID: synthM4, Description: "add t4", Up: SQL(`CREATE TABLE synth.t4 (id integer PRIMARY KEY)`),
		Down: SQL(`DROP TABLE synth.t4`), DataLoss: "drops synth.t4"}
}

// verifySynthRC2 is the synthetic frozen verifier: exactly {version, items}
// (plus schema_migrations when told to ignore it) and the marker row 1.
func verifySynthRC2(ctx context.Context, tx pgx.Tx, mode RC2Mode) error {
	rows, err := tx.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'synth' AND c.relkind IN ('r','p','v','m','f') ORDER BY 1`)
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	want := "items,version"
	if mode == RC2IgnoreHistory {
		var kept []string
		for _, n := range names {
			if n != "schema_migrations" {
				kept = append(kept, n)
			}
		}
		names = kept
	}
	if got := strings.Join(names, ","); got != want {
		return fmt.Errorf("synth is not the RC2 structure: relations %s", got)
	}
	return nil
}

type synthOpt func(*Spec)

func runLocked() synthOpt { return func(s *Spec) { s.RunLocked = true } }

// synthSet builds the synthetic set from defs. sources overrides the
// embedded file contents (for checksum tests).
func synthSet(t *testing.T, defs []Def, sources fstest.MapFS, opts ...synthOpt) *Set {
	t.Helper()
	if sources == nil {
		sources = fstest.MapFS{}
		for _, d := range defs {
			sources[d.ID+".go"] = &fstest.MapFile{Data: []byte("package migrations\n// " + d.ID + "\n")}
		}
	}
	spec := Spec{
		Schema: "synth", Baseline: synthBase, TxLocks: []int64{testTxLock},
		Marker:    Marker{Query: `SELECT v FROM synth.version`, Want: 1},
		VerifyRC2: verifySynthRC2,
	}
	for _, o := range opts {
		o(&spec)
	}
	s, err := NewSet(spec, sources, defs)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// testTxLock stands in for a schema's transaction lock in these tests. It is
// a key of the test family only (internal/advisory owns the real ones).
const testTxLock int64 = 7881644658832759001

// lineLog collects log lines.
type lineLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *lineLog) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *lineLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (l *lineLog) has(t *testing.T, sub string) {
	t.Helper()
	if !strings.Contains(l.text(), sub) {
		t.Fatalf("log lacks %q:\n%s", sub, l.text())
	}
}

func (l *lineLog) lacks(t *testing.T, sub string) {
	t.Helper()
	if strings.Contains(l.text(), sub) {
		t.Fatalf("log has %q:\n%s", sub, l.text())
	}
}

func testDB(t *testing.T) string {
	t.Helper()
	return pgtest.IntegrationCluster(t).TestDatabase(t)
}

func connect(t *testing.T, dsn string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func exec(t *testing.T, conn *pgx.Conn, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := conn.Exec(context.Background(), s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// makeRC2 creates the synthetic schema as RC2 did: the baseline without history.
func makeRC2(t *testing.T, dsn string) {
	t.Helper()
	conn := connect(t, dsn)
	exec(t, conn, synthBaselineSQL...)
	conn.Close(context.Background()) // its statistics are flushed when the backend exits
}

// waitSessionsGone waits until the only client sessions left in the database of
// dsn are keep's. A closed connection's backend exits asynchronously: until it
// has, a rollback sees another session, and its writes may still be missing
// from the statistics views.
func waitSessionsGone(t *testing.T, dsn string, keep ...*pgx.Conn) {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Polled from another database, so the poll is not one of the sessions.
	admin, err := pgx.Connect(ctx, pgtest.IntegrationCluster(t).AdminDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	pids := []int32{}
	for _, c := range keep {
		pids = append(pids, int32(c.PgConn().PID()))
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var n int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
WHERE datname = $1 AND backend_type = 'client backend' AND NOT pid = ANY($2)`, cfg.Database, pids).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d other sessions still connected to %s", n, cfg.Database)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func opts(l *lineLog) Options {
	return Options{AppVersion: "test", Log: l, LockTimeout: 2 * time.Second}
}

func history(t *testing.T, conn *pgx.Conn) []string {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT id || CASE WHEN adopted THEN ' adopted' ELSE '' END FROM synth.schema_migrations ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func relations(t *testing.T, conn *pgx.Conn) string {
	t.Helper()
	rows, err := conn.Query(context.Background(), `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'synth' AND c.relkind = 'r' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, ",")
}

// writeCounters is the sum of the write counters of every table in synth and
// the catalog's relation count: proof that nothing was written. keep are the
// sessions besides conn that the test holds open and that wrote nothing.
func writeCounters(t *testing.T, conn *pgx.Conn, keep ...*pgx.Conn) string {
	t.Helper()
	// A session's counters are complete once it has exited: wait for that, or
	// writes made before this call may show up only in a later one.
	waitSessionsGone(t, conn.Config().ConnString(), append(keep, conn)...)
	var w, rels, hist int64
	if err := conn.QueryRow(context.Background(), `SELECT
COALESCE((SELECT sum(n_tup_ins + n_tup_upd + n_tup_del) FROM pg_stat_user_tables WHERE schemaname = 'synth'), 0),
(SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'synth')`).Scan(&w, &rels); err != nil {
		t.Fatal(err)
	}
	var hasHistory bool
	if err := conn.QueryRow(context.Background(), `SELECT to_regclass('synth.schema_migrations') IS NOT NULL`).Scan(&hasHistory); err != nil {
		t.Fatal(err)
	}
	if hasHistory {
		if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM synth.schema_migrations`).Scan(&hist); err != nil {
			t.Fatal(err)
		}
	}
	return fmt.Sprintf("writes=%d relations=%d history=%d", w, rels, hist)
}

// advisoryHolders counts the sessions holding key in the test database (from
// another session; advisory locks are per database, other packages share the
// cluster).
func advisoryHolders(t *testing.T, dsn string, key int64) int {
	t.Helper()
	conn := connect(t, dsn)
	var n int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'
AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid AND objsubid = 1 AND granted`, key).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
