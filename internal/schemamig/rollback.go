package schemamig

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// RollbackOptions configures Rollback and DropHistory. Options.Create,
// VerifyOnly and RunLock are ignored.
type RollbackOptions struct {
	Options
	// DryRun reports the outcome with read-only status only: no lock, no write.
	DryRun bool
	// AllowOtherSessions skips the refusal while other client backends are
	// connected (D11: a best-effort safeguard, not a protection).
	AllowOtherSessions bool
}

// RollbackOutcome is what a rollback command did or, in a dry run, would do.
type RollbackOutcome int

const (
	// RolledBack: the named migration was reversed.
	RolledBack RollbackOutcome = iota + 1
	// NotApplied: the named migration is not applied (a repeated command).
	NotApplied
	// WouldRollBack: a dry run that found the rollback possible.
	WouldRollBack
	// HistoryRemoved: DropHistory removed schema_migrations.
	HistoryRemoved
	// NoHistory: DropHistory found no history table on an exact RC2 schema.
	NoHistory
	// WouldRemoveHistory: a DropHistory dry run that found the removal possible.
	WouldRemoveHistory
)

const otherSessionsSQL = `SELECT count(*) FROM pg_stat_activity
WHERE datname = current_database() AND pid <> pg_backend_pid() AND backend_type = 'client backend'`

// Rollback reverses exactly the named migration (D13), which must be the latest
// applied one of its schema. The schema comes from the registry. A registered
// migration that is not applied is a no-op (NotApplied), so repeating a
// command converges; reversing the next migration needs a new command naming
// it. The rollback step is one transaction: delete the history row first,
// run Down, COMMIT.
func Rollback(ctx context.Context, dsn string, reg *Registry, id string, o RollbackOptions) (RollbackOutcome, error) {
	o.defaults()
	set, mig, ok := reg.Lookup(id)
	if !ok {
		o.Log.Printf("schema rollback: unknown migration id %s", id)
		return 0, fmt.Errorf("schema rollback: %w %s (a typo, or a migration of another release)", ErrUnknownID, id)
	}
	label := "schema rollback " + set.Schema()
	m := mig.(*migration)

	if o.DryRun {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return 0, err
		}
		defer closeConn(conn)
		rep, err := StatusReadOnly(ctx, conn, set)
		if err != nil {
			return 0, err
		}
		out, err := decideRollback(rep, m, label, o.Log)
		if err != nil || out == NotApplied {
			return out, err
		}
		o.Log.Printf("%s: dry run: would reverse %s (%s): %s", label, m.def.ID, m.def.Description, m.def.DataLoss)
		return WouldRollBack, nil
	}

	lc, err := openLockConn(ctx, dsn)
	if err != nil {
		return 0, fmt.Errorf("%s: connecting: %w", label, err)
	}
	defer func() { _ = lc.release() }()
	r := &runner{lc: lc, o: o.Options}
	if err := lc.acquire(ctx, schemaLockKey, label, o.Wait, o.Log); err != nil {
		return 0, err
	}
	if set.spec.RunLocked {
		if err := r.takeRunLockFor(ctx, set.Schema(), "schema rollback"); err != nil {
			return 0, err
		}
	}
	rep, err := Status(ctx, lc.conn, set)
	if err != nil {
		return 0, err
	}
	out, err := decideRollback(rep, m, label, o.Log)
	if err != nil || out == NotApplied {
		return out, err
	}
	if err := r.checkOtherSessions(ctx, label, o.AllowOtherSessions); err != nil {
		return 0, err
	}
	if err := r.checkPrivileges(ctx, set); err != nil {
		return 0, err
	}
	o.Log.Printf("%s: %s (%s): %s", label, m.def.ID, m.def.Description, m.def.DataLoss)
	oc, d, err := r.inTx(ctx, set, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM `+set.Schema()+`.schema_migrations WHERE id = $1`, m.def.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return controlledError("the history row of " + m.def.ID + " disappeared")
		}
		return m.Down(ctx, tx)
	})
	switch oc {
	case committed:
		o.Log.Printf("%s: [ok] %s (%d ms)", label, m.def.ID, d.Milliseconds())
		return RolledBack, nil
	case unknown:
		o.Log.Printf("%s: [unknown] %s: %s", label, m.def.ID, ErrCommitOutcomeUnknown)
		return 0, &StepError{Verb: "schema rollback", Schema: set.Schema(), Step: "rollback of", ID: m.def.ID, Err: ErrCommitOutcomeUnknown}
	}
	o.Log.Printf("%s: [failed] %s after %d ms: %s; the migration is still applied", label, m.def.ID, d.Milliseconds(), describe(err))
	return 0, &StepError{Verb: "schema rollback", Schema: set.Schema(), Step: "rollback of", ID: m.def.ID, Cause: describe(err), Err: err}
}

// decideRollback applies the decision table of plan §12 to the history.
func decideRollback(rep *Report, m *migration, label string, log Logger) (RollbackOutcome, error) {
	refuse := func(err error, detail string) (RollbackOutcome, error) {
		e := fmt.Errorf("%s: %w: %s", label, err, detail)
		log.Printf("%s: %s", label, detail)
		return 0, e
	}
	switch rep.State {
	case StateAbsent, StateAdoptionPending:
		return refuse(ErrRollbackRefused, "the schema is "+rep.State.String()+"; nothing to roll back")
	case StateRefused:
		// Every refused state is refused here too: a rollback never runs on a
		// history the runner would not run on.
		err := rep.Err()
		log.Printf("%s", err)
		return 0, err
	}
	applied := false
	for _, a := range rep.Applied {
		if a.ID == m.def.ID {
			applied = true
		}
	}
	if !applied {
		log.Printf("%s: %s is not applied; nothing to roll back", label, m.def.ID)
		return NotApplied, nil
	}
	if latest := rep.Latest(); latest != m.def.ID {
		return refuse(ErrNotLatest, fmt.Sprintf("%s is not the latest applied migration of %s; roll back %s first", m.def.ID, rep.Schema, latest))
	}
	if !m.Reversible() {
		log.Printf("%s: %s is irreversible: %s", label, m.def.ID, m.irreversibleReason())
		return 0, fmt.Errorf("%s: %s: %w: %s", label, m.def.ID, ErrIrreversible, m.irreversibleReason())
	}
	return WouldRollBack, nil
}

func (r *runner) takeRunLockFor(ctx context.Context, schema, verb string) error {
	ok, err := r.lc.tryLock(ctx, runLockKey)
	if err != nil {
		return err
	}
	if !ok {
		r.o.Log.Printf("%s %s: %s", verb, schema, ErrLegacyOperationRunning)
		return &StatusError{Schema: schema, Err: ErrLegacyOperationRunning}
	}
	r.haveRunLock = true
	return nil
}

func (r *runner) checkOtherSessions(ctx context.Context, label string, allow bool) error {
	if allow {
		return nil
	}
	var n int
	if err := r.lc.conn.QueryRow(ctx, otherSessionsSQL).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	r.o.Log.Printf("%s: %d other client sessions are connected; stop the services and automated container updates first", label, n)
	return fmt.Errorf("%s: %w (%d); stop the services and any automated container updates (Watchtower or similar) "+
		"for the whole rollback, or pass --allow-other-sessions", label, ErrOtherSessions, n)
}

// DropHistory removes the history table of a schema reduced to its RC2
// baseline (D10), so that an 0.8.0-rc2 binary accepts the schema again. One
// transaction: the frozen RC2 verifier checks every other object, the table
// is dropped, and the verifier checks the exact RC2 structure. Repeating it on
// an exact RC2 schema without history is a no-op.
func DropHistory(ctx context.Context, dsn string, set *Set, o RollbackOptions) (RollbackOutcome, error) {
	o.defaults()
	label := "schema rollback " + set.Schema()
	base := set.list[0].def.ID

	decide := func(q pgx.Tx, rep *Report) (RollbackOutcome, error) {
		switch rep.State {
		case StateAbsent:
			o.Log.Printf("%s: the schema does not exist; nothing to remove", label)
			return 0, fmt.Errorf("%s: %w: the schema does not exist", label, ErrRollbackRefused)
		case StateAdoptionPending:
			if err := set.spec.VerifyRC2(ctx, q, RC2Adopt); err != nil {
				return 0, rc2Mismatch(set, err, o.Log)
			}
			o.Log.Printf("%s: the schema has no migration history and is the exact 0.8.0-rc2 structure; nothing to remove", label)
			return NoHistory, nil
		}
		if rep.State == StateRefused {
			err := rep.Err()
			o.Log.Printf("%s", err)
			return 0, err
		}
		if len(rep.Applied) != 1 || rep.Applied[0].ID != base {
			var first []string
			for i := len(rep.Applied) - 1; i >= 0; i-- {
				if rep.Applied[i].ID != base {
					first = append(first, rep.Applied[i].ID)
				}
			}
			detail := "the history is not just the RC2 baseline; roll back first, newest first: " + strings.Join(first, ", ")
			o.Log.Printf("%s: %s", label, detail)
			return 0, fmt.Errorf("%s: %w: %s", label, ErrRollbackRefused, detail)
		}
		return WouldRemoveHistory, nil
	}

	if o.DryRun {
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			return 0, err
		}
		defer closeConn(conn)
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return 0, err
		}
		defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
		rep, err := Status(ctx, tx, set)
		if err != nil {
			return 0, err
		}
		out, err := decide(tx, rep)
		if err == nil && out == WouldRemoveHistory {
			if err := set.spec.VerifyRC2(ctx, tx, RC2IgnoreHistory); err != nil {
				return 0, rc2Mismatch(set, err, o.Log)
			}
			o.Log.Printf("%s: dry run: would remove the migration history (only %s remains)", label, base)
		}
		return out, err
	}

	lc, err := openLockConn(ctx, dsn)
	if err != nil {
		return 0, fmt.Errorf("%s: connecting: %w", label, err)
	}
	defer func() { _ = lc.release() }()
	r := &runner{lc: lc, o: o.Options}
	if err := lc.acquire(ctx, schemaLockKey, label, o.Wait, o.Log); err != nil {
		return 0, err
	}
	if set.spec.RunLocked {
		if err := r.takeRunLockFor(ctx, set.Schema(), "schema rollback"); err != nil {
			return 0, err
		}
	}
	var out RollbackOutcome
	var verifyErr, decErr error
	oc, _, err := r.inTx(ctx, set, func(ctx context.Context, tx pgx.Tx) error {
		rep, err := Status(ctx, tx, set)
		if err != nil {
			return err
		}
		if out, decErr = decide(tx, rep); decErr != nil || out != WouldRemoveHistory {
			return errStop
		}
		if err := r.checkOtherSessionsTx(ctx, tx, label, o.AllowOtherSessions); err != nil {
			return err
		}
		if err := set.spec.VerifyRC2(ctx, tx, RC2IgnoreHistory); err != nil {
			verifyErr = err
			return err
		}
		if _, err := tx.Exec(ctx, `DROP TABLE `+set.Schema()+`.schema_migrations`); err != nil {
			return err
		}
		if err := set.spec.VerifyRC2(ctx, tx, RC2Adopt); err != nil {
			verifyErr = err
			return err
		}
		return nil
	})
	switch {
	case oc == committed:
		o.Log.Printf("%s: [ok] the migration history was removed; the schema is the exact 0.8.0-rc2 structure again", label)
		return HistoryRemoved, nil
	case oc == unknown:
		o.Log.Printf("%s: [unknown] history removal: %s", label, ErrCommitOutcomeUnknown)
		return 0, fmt.Errorf("%s: %w", label, ErrCommitOutcomeUnknown)
	case errors.Is(err, errStop):
		if decErr != nil {
			return 0, decErr
		}
		return out, nil
	case verifyErr != nil && IsFinding(verifyErr):
		return 0, rc2Mismatch(set, verifyErr, o.Log)
	}
	return 0, err
}

// errStop ends DropHistory's transaction without writing.
var errStop = errors.New("stop")

func (r *runner) checkOtherSessionsTx(ctx context.Context, tx pgx.Tx, label string, allow bool) error {
	if allow {
		return nil
	}
	var n int
	if err := tx.QueryRow(ctx, otherSessionsSQL).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	return fmt.Errorf("%s: %w (%d); stop the services and any automated container updates (Watchtower or similar) "+
		"for the whole rollback, or pass --allow-other-sessions", label, ErrOtherSessions, n)
}

// rc2Mismatch is the refusal for a verifier finding. A failure to read the
// catalog (IsFinding false) is returned as it is, never as a mismatch.
func rc2Mismatch(set *Set, err error, log Logger) error {
	if !IsFinding(err) {
		return err
	}
	e := &StatusError{Schema: set.Schema(), Err: ErrRC2Mismatch, Detail: err.Error()}
	log.Printf("%s", e)
	return e
}

func closeConn(conn *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	_ = conn.Close(ctx)
}
