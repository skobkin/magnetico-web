package schemamig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/skobkin/magnetico-web/internal/pgtest"
)

func withVerifier(v func(ctx context.Context, tx pgx.Tx, mode RC2Mode) error) synthOpt {
	return func(s *Spec) { s.VerifyRC2 = v }
}

func withGuard(g func(ctx context.Context, q Querier) error) synthOpt {
	return func(s *Spec) { s.Guard = g }
}

// connResetHost is the host part of pgtest.ConnResetAddress.
var connResetHost = strings.Split(pgtest.ConnResetAddress, ":")[0]

// noConnectionDetails fails when the controlled text of err (what the CLI and
// the services log) or a log line names the connection's addresses.
func noConnectionDetails(t *testing.T, err error, l *lineLog) {
	t.Helper()
	if text, ok := Controlled(err); ok && strings.Contains(text, connResetHost) {
		t.Errorf("the controlled text names the connection: %s", text)
	}
	l.lacks(t, connResetHost)
}

func TestIsFindingSeparatesFindingsFromReadFailures(t *testing.T) {
	conn, err := pgx.Connect(context.Background(), testDB(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(context.Background())
	_, closedErr := conn.Exec(context.Background(), `SELECT 1`)
	if closedErr == nil {
		t.Fatal("a closed connection ran a statement")
	}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"verifier finding":    {errors.New("synth is not the RC2 structure: relations items"), true},
		"guard finding":       {errors.New("a legacy magnetico schema was detected (public.files)"), true},
		"nil":                 {nil, false},
		"SQLSTATE":            {fmt.Errorf("reading: %w", &pgconn.PgError{Severity: "ERROR", Code: "42P01"}), false},
		"connection reset":    {pgtest.ConnResetError(), false},
		"cancelled":           {fmt.Errorf("reading: %w", context.Canceled), false},
		"deadline":            {fmt.Errorf("reading: %w", context.DeadlineExceeded), false},
		"unexpected EOF":      {fmt.Errorf("failed to receive message: %w", io.ErrUnexpectedEOF), false},
		"EOF":                 {io.EOF, false},
		"closed network conn": {fmt.Errorf("write: %w", net.ErrClosed), false},
		"closed pgx conn":     {closedErr, false},
	} {
		if got := IsFinding(c.err); got != c.want {
			t.Errorf("%s: IsFinding(%v) = %v, want %v", name, c.err, got, c.want)
		}
	}
}

// A guard that cannot read the catalog does not refuse the schema: Status
// returns the error, and nothing names the connection.
func TestGuardReadFailureIsAnErrorNotARefusal(t *testing.T) {
	dsn := testDB(t)
	set := synthSet(t, []Def{synthBaseline()}, nil, withGuard(func(context.Context, Querier) error {
		return pgtest.ConnResetError()
	}))
	rep, err := Status(context.Background(), connect(t, dsn), set)
	if err == nil || rep != nil {
		t.Fatalf("status %+v, %v: want the read failure as an error", rep, err)
	}
	l := &lineLog{}
	o := opts(l)
	o.Create = true
	_, err = Migrate(context.Background(), dsn, []*Set{set}, o)
	if err == nil || errors.Is(err, ErrGuard) {
		t.Fatalf("migrate: %v, want a read failure, not a guard refusal", err)
	}
	noConnectionDetails(t, err, l)
	if got := relations(t, connect(t, dsn)); got != "" {
		t.Fatalf("relations %q: the schema was created", got)
	}
}

// A verifier that cannot read the catalog during adoption is a failed step,
// not an RC2 mismatch, and nothing names the connection.
func TestAdoptionReadFailureIsAFailedStepNotAMismatch(t *testing.T) {
	dsn := testDB(t)
	makeRC2(t, dsn)
	set := synthSet(t, []Def{synthBaseline()}, nil, withVerifier(func(context.Context, pgx.Tx, RC2Mode) error {
		return pgtest.ConnResetError()
	}))
	l := &lineLog{}
	_, err := Migrate(context.Background(), dsn, []*Set{set}, opts(l))
	var se *StepError
	if errors.Is(err, ErrRC2Mismatch) || !errors.As(err, &se) {
		t.Fatalf("adoption: %v, want a failed step", err)
	}
	noConnectionDetails(t, err, l)
	l.lacks(t, ErrRC2Mismatch.Error())
	if got := relations(t, connect(t, dsn)); got != "items,version" {
		t.Fatalf("relations %q: the adoption wrote", got)
	}
}

// The same with a real connection cut by a proxy in the middle of the
// verification.
func TestAdoptionOnACutConnectionIsNotAMismatch(t *testing.T) {
	dsn := testDB(t)
	makeRC2(t, dsn)
	const marker = "adoption-verify-cut"
	proxied := startCommitProxy(t, dsn, cutAtMarker, marker)
	set := synthSet(t, []Def{synthBaseline()}, nil, withVerifier(func(ctx context.Context, tx pgx.Tx, mode RC2Mode) error {
		if _, err := tx.Exec(ctx, `SELECT '`+marker+`'`); err != nil {
			return err
		}
		return verifySynthRC2(ctx, tx, mode)
	}))
	l := &lineLog{}
	_, err := Migrate(context.Background(), proxied, []*Set{set}, opts(l))
	if err == nil || errors.Is(err, ErrRC2Mismatch) {
		t.Fatalf("adoption over a cut connection: %v, want a failed step", err)
	}
	l.lacks(t, ErrRC2Mismatch.Error())
	if got := relations(t, connect(t, dsn)); got != "items,version" {
		t.Fatalf("relations %q: the adoption wrote", got)
	}
}

// History removal: a verifier read failure is returned as it is, never as an
// RC2 mismatch, and the history stays.
func TestHistoryRemovalReadFailureIsNotAMismatch(t *testing.T) {
	dsn := atVersion(t, synthBaseline())
	set := synthSet(t, []Def{synthBaseline()}, nil, withVerifier(func(context.Context, pgx.Tx, RC2Mode) error {
		return pgtest.ConnResetError()
	}))
	l := &lineLog{}
	waitSessionsGone(t, dsn)
	_, err := DropHistory(context.Background(), dsn, set, ropts(l))
	if err == nil || errors.Is(err, ErrRC2Mismatch) {
		t.Fatalf("history removal: %v, want the read failure", err)
	}
	noConnectionDetails(t, err, l)
	if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase {
		t.Fatalf("history %q", got)
	}
}

// Two identifiers with the same timestamp: under a collation that ignores
// punctuation (as glibc's en_US.UTF-8 does) the history sorts them the other
// way round than the set (bytewise). The newest applied migration is still
// the set's, so the rollback order is the set's.
func TestHistoryOrderIsBytewiseUnderAPunctuationIgnoringCollation(t *testing.T) {
	const (
		idAZ = "2026_12_01_090000__a_z"
		idAB = "2026_12_01_090000__ab"
	)
	defAZ := Def{ID: idAZ, Description: "add t_az", Up: SQL(`CREATE TABLE synth.t_az (id integer)`),
		Down: SQL(`DROP TABLE synth.t_az`), DataLoss: "drops synth.t_az"}
	defAB := Def{ID: idAB, Description: "add t_ab", Up: SQL(`CREATE TABLE synth.t_ab (id integer)`),
		Down: SQL(`DROP TABLE synth.t_ab`), DataLoss: "drops synth.t_ab"}
	defs := []Def{synthBaseline(), defAZ, defAB}
	dsn := atVersion(t, defs...)
	set := synthSet(t, defs, nil)
	if ms := set.Migrations(); ms[len(ms)-1].ID() != idAB {
		t.Fatalf("the set's newest migration is %s", ms[len(ms)-1].ID())
	}

	func() {
		conn, err := pgx.Connect(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		exec(t, conn,
			`CREATE COLLATION punct_ignoring (provider = icu, locale = 'und-u-ka-shifted')`,
			`ALTER TABLE synth.schema_migrations ALTER COLUMN id TYPE text COLLATE punct_ignoring`)
		var order string
		if err := conn.QueryRow(context.Background(),
			`SELECT string_agg(id, ',' ORDER BY id) FROM synth.schema_migrations`).Scan(&order); err != nil {
			t.Fatal(err)
		}
		if order != synthBase+","+idAB+","+idAZ {
			t.Fatalf("the collation does not reorder the identifiers: %s", order)
		}
		rep, err := Status(context.Background(), conn, set)
		if err != nil || rep.State != StateCurrent || rep.Latest() != idAB {
			t.Fatalf("status %v (latest %s), %v", rep.State, rep.Latest(), err)
		}
	}()

	reg, err := NewRegistry(set)
	if err != nil {
		t.Fatal(err)
	}
	l := &lineLog{}
	if _, err := Rollback(context.Background(), dsn, reg, idAZ, ropts(l)); !errors.Is(err, ErrNotLatest) {
		t.Fatalf("rollback of %s: %v, want ErrNotLatest", idAZ, err)
	}
	waitSessionsGone(t, dsn)
	if out, err := Rollback(context.Background(), dsn, reg, idAB, ropts(l)); err != nil || out != RolledBack {
		t.Fatalf("rollback of %s: %v, %v", idAB, out, err)
	}
	conn := connect(t, dsn)
	rep, err := Status(context.Background(), conn, set)
	if err != nil || rep.State != StatePending || strings.Join(rep.PendingIDs(), ",") != idAB {
		t.Fatalf("after the rollback: %v pending %v, %v", rep.State, rep.PendingIDs(), err)
	}
}

// A COMMIT the server answers with ROLLBACK (the transaction had failed)
// is a definite failure, not an unknown outcome.
func TestCommitAnsweredWithRollbackIsAFailedStep(t *testing.T) {
	swallowing := Def{ID: synthM2, Description: "add t2", Up: SQL(`CREATE TABLE synth.t2 (id integer PRIMARY KEY)`),
		Down: Func(func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `SELECT 1/0`) // the error is lost: the transaction is aborted
			return nil
		}), DataLoss: "drops synth.t2"}
	dsn := atVersion(t, synthBaseline(), swallowing)
	reg, _ := synthRegistry(t, synthBaseline(), swallowing)
	l := &lineLog{}
	waitSessionsGone(t, dsn)
	_, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(l))
	if !errors.Is(err, pgx.ErrTxCommitRollback) || errors.Is(err, ErrCommitOutcomeUnknown) {
		t.Fatalf("rollback: %v, want a failure rolled back at COMMIT", err)
	}
	l.has(t, "[failed] "+synthM2)
	l.has(t, "rolled the transaction back at COMMIT")
	l.lacks(t, "[unknown]")
	if got := strings.Join(history(t, connect(t, dsn)), ","); got != synthBase+","+synthM2 {
		t.Fatalf("history %q", got)
	}
}

// A session terminated during COMMIT (FATAL) leaves the outcome unknown: the
// server may have committed before it ended the session.
func TestFatalErrorDuringCommitIsAnUnknownOutcome(t *testing.T) {
	dsn := atVersion(t, synthBaseline())
	dying := Def{ID: synthM2, Description: "add t2", Up: SQL(
		`CREATE TABLE synth.t2 (id integer PRIMARY KEY)`,
		`CREATE FUNCTION synth.end_session() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN PERFORM pg_terminate_backend(pg_backend_pid()); RETURN NULL; END $$`,
		`CREATE CONSTRAINT TRIGGER end_session AFTER INSERT ON synth.t2 DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION synth.end_session()`,
		`INSERT INTO synth.t2 VALUES (1)`),
		Down: SQL(`DROP TABLE synth.t2`, `DROP FUNCTION synth.end_session()`), DataLoss: "drops synth.t2"}
	l := &lineLog{}
	_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), dying}, nil)}, opts(l))
	if !errors.Is(err, ErrCommitOutcomeUnknown) {
		t.Fatalf("migrate: %v, want an unknown COMMIT outcome", err)
	}
	l.has(t, "[unknown] "+synthM2)
	l.lacks(t, "[failed]")
}

// waitOnTxLock runs fn while another session holds the schema's transaction
// lock; once fn waits for it, during runs on that session, then the lock is
// released. It returns fn's error.
func waitOnTxLock(t *testing.T, dsn string, fn func() error, during func(conn *pgx.Conn)) error {
	t.Helper()
	holder := connect(t, dsn)
	exec(t, holder, fmt.Sprintf(`SELECT pg_advisory_lock(%d)`, testTxLock))
	var wg sync.WaitGroup
	var err error
	wg.Add(1)
	go func() {
		defer wg.Done()
		err = fn()
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if qerr := holder.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory'
AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid AND NOT granted`, testTxLock).Scan(&waiting); qerr != nil {
			t.Fatal(qerr)
		}
		if waiting > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the runner never waited for the transaction lock")
		}
		time.Sleep(20 * time.Millisecond)
	}
	during(holder)
	exec(t, holder, fmt.Sprintf(`SELECT pg_advisory_unlock(%d)`, testTxLock))
	wg.Wait()
	return err
}

// The package's own failure texts reach the operator as they are, not as a
// Go type name.
func TestOwnFailureTextsAreShown(t *testing.T) {
	t.Run("schema appeared during initialisation", func(t *testing.T) {
		dsn := testDB(t)
		l := &lineLog{}
		o := opts(l)
		o.Create = true
		err := waitOnTxLock(t, dsn, func() error {
			_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, o)
			return err
		}, func(conn *pgx.Conn) { exec(t, conn, `CREATE SCHEMA synth`) })
		const want = "the schema appeared while it was being initialised"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("initialisation: %v, want %q", err, want)
		}
		l.has(t, want)
	})
	t.Run("history row disappeared during a rollback", func(t *testing.T) {
		dsn := atVersion(t, synthBaseline(), synthM2Def())
		reg, _ := synthRegistry(t, synthBaseline(), synthM2Def())
		l := &lineLog{}
		o := ropts(l)
		o.AllowOtherSessions = true
		err := waitOnTxLock(t, dsn, func() error {
			_, err := Rollback(context.Background(), dsn, reg, synthM2, o)
			return err
		}, func(conn *pgx.Conn) {
			exec(t, conn, `DELETE FROM synth.schema_migrations WHERE id = '`+synthM2+`'`)
		})
		want := "the history row of " + synthM2 + " disappeared"
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("rollback: %v, want %q", err, want)
		}
		l.has(t, want)
	})
}

func withMarker(query string) synthOpt { return func(s *Spec) { s.Marker.Query = query } }

// A failure to read the generation marker (a lost connection, an expired
// context) is an error, not a refused schema; a marker that is genuinely
// absent or malformed is still refused as a wrong generation.
func TestGenerationMarkerReadFailureIsAnError(t *testing.T) {
	statusIn := func(t *testing.T, ctx context.Context, dsn string, set *Set, wrap func(pgx.Tx) pgx.Tx) (*Report, error) {
		t.Helper()
		conn := connect(t, dsn)
		tx, err := conn.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		return Status(ctx, wrap(tx), set)
	}
	same := func(tx pgx.Tx) pgx.Tx { return tx }

	t.Run("connection lost by the marker query", func(t *testing.T) {
		dsn := atVersion(t, synthBaseline())
		set := synthSet(t, []Def{synthBaseline()}, nil)
		rep, err := statusIn(t, context.Background(), dsn, set, func(tx pgx.Tx) pgx.Tx {
			return pgtest.FailingTx{Tx: tx, Marker: "synth.version", Err: pgtest.ConnResetError()}
		})
		if err == nil || rep != nil {
			t.Fatalf("status %+v, %v: want the read failure as an error", rep, err)
		}
	})
	t.Run("context expired while the marker rows are read", func(t *testing.T) {
		dsn := atVersion(t, synthBaseline())
		set := synthSet(t, []Def{synthBaseline()}, nil,
			withMarker(`SELECT v FROM synth.version CROSS JOIN LATERAL (SELECT pg_sleep(5)) s`))
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		rep, err := statusIn(t, ctx, dsn, set, same)
		if err == nil || rep != nil {
			t.Fatalf("status %+v, %v: want the read failure as an error", rep, err)
		}
	})
	for name, change := range map[string]string{
		"marker table dropped":   `DROP TABLE synth.version`,
		"marker column renamed":  `ALTER TABLE synth.version RENAME COLUMN v TO w`,
		"marker of another type": `ALTER TABLE synth.version ALTER COLUMN v TYPE interval USING make_interval(secs => v)`,
	} {
		t.Run(name, func(t *testing.T) {
			dsn := atVersion(t, synthBaseline())
			exec(t, connect(t, dsn), change)
			rep, err := statusIn(t, context.Background(), dsn, synthSet(t, []Def{synthBaseline()}, nil), same)
			if err != nil || rep.State != StateRefused || !errors.Is(rep.Err(), ErrGeneration) {
				t.Fatalf("status %+v, %v: want a refused generation", rep, err)
			}
		})
	}
}
