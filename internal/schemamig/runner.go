package schemamig

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Defaults (D4 and plan §7).
const (
	DefaultLockTimeout = 5 * time.Second
	DefaultRetries     = 3
	// DefaultServiceWait is the services' bound on waiting for SchemaMigrate.
	DefaultServiceWait = 10 * time.Minute
	idleInTxTimeout    = 60 * time.Second
)

// Logger receives the progress lines (*log.Logger satisfies it).
type Logger interface {
	Printf(format string, args ...any)
}

type discard struct{}

func (discard) Printf(string, ...any) {}

// Options configures Migrate.
type Options struct {
	// AppVersion is recorded with every history row.
	AppVersion string
	// VerifyOnly never writes: an adoption or pending migration is returned
	// as ErrAdoptionPending or ErrPending (automatic migration disabled).
	VerifyOnly bool
	// Create initialises an absent schema (baseline + every migration).
	// Without it an absent schema is ErrSchemaAbsent.
	Create bool
	// LockTimeout is the lock_timeout of each migration transaction.
	LockTimeout time.Duration
	// Retries bounds the retries after a lock timeout (SQLSTATE 55P03).
	Retries int
	// Wait bounds the wait for SchemaMigrate (0: until ctx ends).
	Wait time.Duration
	// RunLock is a legacy data migration command's run-lock connection, which
	// already holds MigrationRun. The runner then takes no MigrationRun itself
	// and runs every transaction on this connection (plan §6). The caller
	// must not use the connection concurrently.
	RunLock *pgx.Conn
	// RunLockedCheck, when set, runs on the lock connection right after the
	// runner took MigrationRun itself (never with RunLock), before the first
	// write to a RunLocked schema. Its error stops the run before anything is
	// written. Ingest rechecks the incomplete-import guard here, so an import
	// that started after its unlocked check cannot be overtaken (plan §6).
	RunLockedCheck func(ctx context.Context, q Querier) error
	// Log receives the progress lines (nil: discarded).
	Log Logger
}

func (o *Options) defaults() {
	if o.LockTimeout <= 0 {
		o.LockTimeout = DefaultLockTimeout
	}
	if o.Retries <= 0 {
		o.Retries = DefaultRetries
	}
	if o.Log == nil {
		o.Log = discard{}
	}
	if o.AppVersion == "" {
		o.AppVersion = "unknown"
	}
}

// SchemaResult is what Migrate did to one schema.
type SchemaResult struct {
	Schema  string
	Created bool     // initialised by this run
	Adopted bool     // the RC2 baseline was recorded by adoption
	Applied []string // migrations applied by this run, in order
}

// Result lists the schemas in the order they were processed.
type Result struct {
	Schemas []SchemaResult
}

// Migrate brings every schema of sets up to date, in the given order, under
// the locks of plan §6: SchemaMigrate (bounded wait), then, for a RunLocked
// schema that needs a write, MigrationRun with a try-lock that never waits
// (busy: a legacy data migration operation runs, and the schema is
// postponed), then the schema's transaction keys inside each transaction.
// A legacy command holds MigrationRun and then waits for SchemaMigrate; the
// runner never waits for MigrationRun, so no cycle is possible. Taking
// SchemaMigrate first is what lets concurrent runners (several ingest
// instances) wait for each other instead of mistaking each other's
// MigrationRun for a legacy operation. It stops at the first schema that
// fails; the results of the schemas before it stay committed.
//
// With RunLock, a failure to release SchemaMigrate on the borrowed connection,
// or the loss of its MigrationRun, is returned (ErrLockLost, joined to any
// other error): the legacy command must abort, never continue unprotected.
func Migrate(ctx context.Context, dsn string, sets []*Set, o Options) (res Result, err error) {
	o.defaults()
	var lc *lockConn
	if o.RunLock != nil {
		lc = borrowLockConn(o.RunLock, runLockKey)
	} else {
		if lc, err = openLockConn(ctx, dsn); err != nil {
			return res, fmt.Errorf("schema migration: connecting: %w", err)
		}
	}
	defer func() {
		if rerr := lc.release(); rerr != nil {
			o.Log.Printf("schema migration: %s", rerr)
			err = errors.Join(err, fmt.Errorf("schema migration: %w", rerr))
		}
	}()

	r := &runner{lc: lc, o: o}
	if o.RunLock != nil {
		owns, err := lc.ownsKey(ctx, runLockKey)
		if err != nil {
			return res, err
		}
		if !owns {
			lc.keep = nil // reported here, once
			return res, fmt.Errorf("schema migration: %w", &LockLostError{Details: []string{"the run-lock connection does not hold MigrationRun"}})
		}
		r.haveRunLock = true
	}

	if !o.VerifyOnly {
		if err := lc.acquire(ctx, schemaLockKey, "schema migration", o.Wait, o.Log); err != nil {
			return res, err
		}
	}
	for _, s := range sets {
		sr, err := r.migrateSchema(ctx, s)
		res.Schemas = append(res.Schemas, sr)
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

type runner struct {
	lc          *lockConn
	o           Options
	haveRunLock bool
}

func (r *runner) takeRunLock(ctx context.Context, schema string) error {
	if r.haveRunLock {
		return nil
	}
	ok, err := r.lc.tryLock(ctx, runLockKey)
	if err != nil {
		return err
	}
	if !ok {
		r.o.Log.Printf("schema migration %s: %s", schema, ErrLegacyOperationRunning)
		return &StatusError{Schema: schema, Err: ErrLegacyOperationRunning}
	}
	r.haveRunLock = true
	if r.o.RunLockedCheck != nil {
		if err := r.o.RunLockedCheck(ctx, r.lc.conn); err != nil {
			return err
		}
	}
	return nil
}

func (r *runner) migrateSchema(ctx context.Context, s *Set) (SchemaResult, error) {
	sr := SchemaResult{Schema: s.Schema()}
	label := "schema migration " + s.Schema()
	rep, err := Status(ctx, r.lc.conn, s)
	if err != nil {
		return sr, err
	}
	switch rep.State {
	case StateRefused:
		err := rep.Err()
		r.o.Log.Printf("%s", err)
		return sr, err
	case StateCurrent:
		r.o.Log.Printf("%s: up to date (%d migrations)", label, len(rep.Applied))
		return sr, nil
	case StateAbsent:
		if !r.o.Create {
			return sr, rep.Err()
		}
		if r.o.VerifyOnly {
			return sr, rep.Err()
		}
	case StateAdoptionPending, StatePending:
		if r.o.VerifyOnly {
			return sr, WithHint(rep.Err(), ManualHint(s.Schema()))
		}
	}

	if s.spec.RunLocked {
		if err := r.takeRunLock(ctx, s.Schema()); err != nil {
			return sr, err
		}
	}

	switch rep.State {
	case StateAbsent:
		if err := r.create(ctx, s, label); err != nil {
			return sr, err
		}
		sr.Created = true
		sr.Applied = append(sr.Applied, s.list[0].def.ID)
	case StateAdoptionPending:
		if err := r.checkPrivileges(ctx, s); err != nil {
			return sr, err
		}
		if err := r.adopt(ctx, s, label); err != nil {
			return sr, err
		}
		sr.Adopted = true
	default:
		if err := r.checkPrivileges(ctx, s); err != nil {
			return sr, err
		}
	}

	rep, err = Status(ctx, r.lc.conn, s)
	if err != nil {
		return sr, err
	}
	if rep.State == StateRefused {
		return sr, rep.Err()
	}
	if len(rep.Pending) > 0 {
		r.o.Log.Printf("%s: %d pending (latest applied %s)", label, len(rep.Pending), rep.Latest())
	}
	for _, m := range rep.Pending {
		if err := r.apply(ctx, s, m.(*migration), label); err != nil {
			return sr, err
		}
		sr.Applied = append(sr.Applied, m.ID())
	}
	r.o.Log.Printf("%s: up to date (%d migrations)", label, len(s.list))
	return sr, nil
}

// checkPrivileges fails before any write when the role may not change the
// schema: CREATE on it, and the rights of the owner of every relation in it.
func (r *runner) checkPrivileges(ctx context.Context, s *Set) error {
	var create bool
	var foreign []string
	if err := r.lc.conn.QueryRow(ctx, `SELECT has_schema_privilege(current_user, $1, 'CREATE'),
COALESCE(array_agg(c.relname ORDER BY c.relname) FILTER (WHERE NOT pg_has_role(current_user, c.relowner, 'USAGE')), '{}')
FROM pg_namespace n LEFT JOIN pg_class c ON c.relnamespace = n.oid AND c.relkind IN ('r','p','v','m','f','S')
WHERE n.nspname = $1 GROUP BY n.oid`, s.Schema()).Scan(&create, &foreign); err != nil {
		return err
	}
	if create && len(foreign) == 0 {
		return nil
	}
	var why []string
	if !create {
		why = append(why, "no CREATE privilege on the schema")
	}
	if len(foreign) > 0 {
		why = append(why, "not the owner of "+strings.Join(foreign, ", "))
	}
	return &StatusError{Schema: s.Schema(), Err: ErrPrivileges, Detail: strings.Join(why, "; "),
		Hint: "run `magnetico migrate schema up --schema " + s.Schema() + "` with the role that owns the schema, " +
			"and start the services with automatic schema migration disabled (…_SCHEMA_AUTO_MIGRATE=false)"}
}

// historyDDL is the per-schema history table (plan §5). Frozen.
func historyDDL(schema string) string {
	return `CREATE TABLE ` + schema + `.schema_migrations (
    id          text        PRIMARY KEY CHECK (id ~ '` + idPatternSQL + `'),
    checksum    bytea       NOT NULL CHECK (octet_length(checksum) = 32),
    applied_at  timestamptz NOT NULL DEFAULT now(),
    duration_ms bigint      NOT NULL CHECK (duration_ms >= 0),
    app_version text        NOT NULL,
    adopted     boolean     NOT NULL DEFAULT false
)`
}

// txBody is one transaction's work after the SET LOCALs and transaction locks.
type txBody func(ctx context.Context, tx pgx.Tx) error

// errDefinite marks a failure that certainly left nothing committed.
type outcome int

const (
	committed outcome = iota
	failed
	unknown
)

// inTx runs body in one transaction on the lock connection, retrying lock
// timeouts. It returns the outcome, the measured duration of the last attempt
// and the error.
func (r *runner) inTx(ctx context.Context, s *Set, body txBody) (outcome, time.Duration, error) {
	var lastErr error
	for attempt := 0; attempt <= r.o.Retries; attempt++ {
		if attempt > 0 {
			d := time.Duration(attempt)*200*time.Millisecond + rand.N(200*time.Millisecond) //nolint:gosec // G404: backoff jitter
			t := time.NewTimer(d)
			select {
			case <-ctx.Done():
				t.Stop()
				return failed, 0, ctx.Err()
			case <-t.C:
			}
		}
		start := time.Now()
		oc, err := r.attempt(ctx, s, body)
		if oc != failed || !isLockTimeout(err) {
			return oc, time.Since(start), err
		}
		lastErr = err
	}
	return failed, 0, &lockTimeoutError{err: lastErr, retries: r.o.Retries}
}

type lockTimeoutError struct {
	err     error
	retries int
}

func (e *lockTimeoutError) Error() string { return describe(e) }
func (e *lockTimeoutError) Unwrap() error { return e.err }

func isLockTimeout(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "55P03"
}

func (r *runner) attempt(ctx context.Context, s *Set, body txBody) (outcome, error) {
	tx, err := r.lc.conn.Begin(ctx)
	if err != nil {
		return failed, err
	}
	rollback := func() {
		rctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		_ = tx.Rollback(rctx)
		cancel()
	}
	setup := []string{
		fmt.Sprintf(`SET LOCAL lock_timeout = '%dms'`, r.o.LockTimeout.Milliseconds()),
		fmt.Sprintf(`SET LOCAL idle_in_transaction_session_timeout = '%dms'`, idleInTxTimeout.Milliseconds()),
	}
	for _, q := range setup {
		if _, err := tx.Exec(ctx, q); err != nil {
			rollback()
			return failed, err
		}
	}
	for _, k := range s.spec.TxLocks {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, k); err != nil {
			rollback()
			return failed, err
		}
	}
	if err := body(ctx, tx); err != nil {
		rollback()
		return failed, err
	}
	if err := tx.Commit(ctx); err != nil {
		var pe *pgconn.PgError
		switch {
		case errors.Is(err, pgx.ErrTxCommitRollback):
			return failed, err // the server answered COMMIT with ROLLBACK
		case errors.As(err, &pe) && pe.Severity != "FATAL" && pe.Severity != "PANIC":
			return failed, err // the server answered: rolled back
		}
		// No answer, or the session was terminated during COMMIT (a FATAL
		// error can follow a local commit, e.g. during a synchronous
		// replication wait): the history decides at the next run.
		return unknown, err
	}
	return committed, nil
}

// controlledError is a failure text of this package (fixed text and
// identifiers only), shown as it is by describe.
type controlledError string

func (e controlledError) Error() string { return string(e) }

// describe renders a database error as SQLSTATE and message (no data values:
// the SQL is ours).
func describe(err error) string {
	var pe *pgconn.PgError
	var lt *lockTimeoutError
	var ce controlledError
	switch {
	case errors.As(err, &lt):
		return fmt.Sprintf("%s (retried %d times)", describe(lt.err), lt.retries)
	case errors.As(err, &pe):
		return fmt.Sprintf("SQLSTATE %s %s", pe.Code, pe.Message)
	case errors.As(err, &ce):
		return string(ce)
	case errors.Is(err, pgx.ErrTxCommitRollback):
		return "the server rolled the transaction back at COMMIT (an earlier statement failed)"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err.Error()
	case pgconn.SafeToRetry(err) || pgconn.Timeout(err):
		return "the connection failed"
	}
	// Other errors may carry connection details: only their class is shown.
	return fmt.Sprintf("%T", err)
}

func insertHistory(ctx context.Context, tx pgx.Tx, schema string, m *migration, app string, adopted bool) error {
	_, err := tx.Exec(ctx, `INSERT INTO `+schema+`.schema_migrations (id, checksum, duration_ms, app_version, adopted)
VALUES ($1, $2, 0, $3, $4)`, m.def.ID, m.checksum, app, adopted)
	return err
}

func setDuration(ctx context.Context, tx pgx.Tx, schema, id string, d time.Duration) error {
	_, err := tx.Exec(ctx, `UPDATE `+schema+`.schema_migrations SET duration_ms = $2 WHERE id = $1`, id, d.Milliseconds())
	return err
}

// finish logs and converts the outcome of a forward transaction.
func (r *runner) finish(label, verb, id string, oc outcome, d time.Duration, err error) error {
	schema := strings.TrimPrefix(label, "schema migration ")
	switch oc {
	case committed:
		r.o.Log.Printf("%s: [ok] %s (%d ms)", label, id, d.Milliseconds())
		return nil
	case unknown:
		r.o.Log.Printf("%s: [unknown] %s: %s", label, id, ErrCommitOutcomeUnknown)
		return &StepError{Verb: "schema migration", Schema: schema, Step: verb, ID: id, Err: ErrCommitOutcomeUnknown}
	}
	r.o.Log.Printf("%s: [failed] %s after %d ms: %s; nothing was recorded", label, id, d.Milliseconds(), describe(err))
	return &StepError{Verb: "schema migration", Schema: schema, Step: verb, ID: id, Cause: describe(err), Err: err}
}

// create initialises an absent schema: the baseline, the history table and
// the baseline's row in one transaction. The absence is re-checked inside.
func (r *runner) create(ctx context.Context, s *Set, label string) error {
	base := s.list[0]
	r.o.Log.Printf("%s: initialising the schema with %s", label, base.def.ID)
	oc, d, err := r.inTx(ctx, s, func(ctx context.Context, tx pgx.Tx) error {
		start := time.Now()
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)`, s.Schema()).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return controlledError("the schema appeared while it was being initialised")
		}
		if err := base.Up(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, historyDDL(s.Schema())); err != nil {
			return err
		}
		if err := insertHistory(ctx, tx, s.Schema(), base, r.o.AppVersion, false); err != nil {
			return err
		}
		return setDuration(ctx, tx, s.Schema(), base.def.ID, time.Since(start))
	})
	return r.finish(label, "initialisation with", base.def.ID, oc, d, err)
}

// adopt records the RC2 baseline in an existing RC2 schema (plan §5): the
// frozen verifier proves the exact RC2 structure, then the history table and
// the adopted baseline row are created. Nothing else is created, altered or
// dropped; a mismatch rolls back and leaves the schema as it was.
func (r *runner) adopt(ctx context.Context, s *Set, label string) error {
	base := s.list[0]
	var mismatch error
	oc, d, err := r.inTx(ctx, s, func(ctx context.Context, tx pgx.Tx) error {
		start := time.Now()
		mismatch = nil // a retried attempt
		if err := s.spec.VerifyRC2(ctx, tx, RC2Adopt); err != nil {
			mismatch = err
			return err
		}
		if _, err := tx.Exec(ctx, historyDDL(s.Schema())); err != nil {
			return err
		}
		if err := insertHistory(ctx, tx, s.Schema(), base, r.o.AppVersion, true); err != nil {
			return err
		}
		return setDuration(ctx, tx, s.Schema(), base.def.ID, time.Since(start))
	})
	// Only a finding is a mismatch: a failure to read the catalog (an
	// SQLSTATE, a cancelled context, a broken connection) is a failed step.
	if mismatch != nil && oc == failed && IsFinding(mismatch) && !r.lc.conn.IsClosed() {
		e := &StatusError{Schema: s.Schema(), Err: ErrRC2Mismatch, Detail: mismatch.Error()}
		r.o.Log.Printf("%s", e)
		return e
	}
	if oc == committed {
		r.o.Log.Printf("%s: adopting the existing 0.8.0-rc2 schema as %s (structure verified)", label, base.def.ID)
	}
	return r.finish(label, "adoption as", base.def.ID, oc, d, err)
}

// apply runs one pending migration (plan §8 step 5): the history row first, so
// that its primary key rejects a second execution, then Up, then the duration.
func (r *runner) apply(ctx context.Context, s *Set, m *migration, label string) error {
	if m == s.list[0] {
		// The baseline creates the schema: it runs only through create, never
		// against a schema that already has a history.
		return &StatusError{Schema: s.Schema(), Err: ErrInvalidHistory,
			Detail: "the baseline " + m.def.ID + " is not recorded in an existing history"}
	}
	r.o.Log.Printf("%s: applying %s", label, m.def.ID)
	oc, d, err := r.inTx(ctx, s, func(ctx context.Context, tx pgx.Tx) error {
		start := time.Now()
		if err := insertHistory(ctx, tx, s.Schema(), m, r.o.AppVersion, false); err != nil {
			return err
		}
		if err := m.Up(ctx, tx); err != nil {
			return err
		}
		return setDuration(ctx, tx, s.Schema(), m.def.ID, time.Since(start))
	})
	return r.finish(label, "migration", m.def.ID, oc, d, err)
}
