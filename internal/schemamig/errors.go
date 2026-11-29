package schemamig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Sentinels. Every refusal wraps one of them in a *StatusError that names the
// schema and, where it applies, the migrations concerned.
var (
	// ErrSchemaAbsent: the schema does not exist (schema initialisation is
	// explicit; no service creates a schema).
	ErrSchemaAbsent = errors.New("the schema does not exist")
	// ErrAdoptionPending: an 0.8.0-rc2 schema without migration history, and
	// this run may not write.
	ErrAdoptionPending = errors.New("the schema is an 0.8.0-rc2 schema without migration history (adoption pending)")
	// ErrPending: migrations are pending, and this run may not write.
	ErrPending = errors.New("schema migrations are pending")
	// ErrUnknownMigration: the history contains a migration this binary does
	// not know, written by a newer release. No downgrade is ever made.
	ErrUnknownMigration = errors.New("the history contains migrations written by a newer release; this binary does not downgrade")
	// ErrChecksumMismatch: a published migration differs from the one applied.
	ErrChecksumMismatch = errors.New("an applied migration differs from this binary's (checksum mismatch); published migrations are immutable")
	// ErrInvalidHistory: the history table exists but is not a prefix of this
	// binary's migration list: it is empty, the baseline is not recorded, or a
	// migration is missing before a newer applied one (out of order). Nothing
	// is ever run against such a schema, the baseline least of all.
	ErrInvalidHistory = errors.New("the migration history is invalid")
	// ErrGeneration: the schema-generation marker is not the 0.8.0 one.
	ErrGeneration = errors.New("the schema-generation marker is not the supported 0.8.0 generation")
	// ErrGuard: the schema's guard refused (a legacy layout is present); it
	// is never touched.
	ErrGuard = errors.New("refusing to touch the database")
	// ErrPrivileges: the role may not change the schema.
	ErrPrivileges = errors.New("the database role may not change the schema")
	// ErrCommitOutcomeUnknown: the connection failed while COMMIT was in
	// flight. The outcome is reconciled from history at the next run.
	ErrCommitOutcomeUnknown = errors.New("the connection failed during COMMIT; the outcome is reconciled from history at the next run")
	// ErrLegacyOperationRunning: a legacy data migration operation holds the
	// run lock, so magneticod and magnetico_migration are not changed now.
	ErrLegacyOperationRunning = errors.New("a legacy data migration operation is running on this database; the schema migration is postponed")
	// ErrLockLost: a session lock was lost, or could not be released, on a
	// borrowed run-lock connection: the legacy operation that owns the
	// connection must abort.
	ErrLockLost = errors.New("a session advisory lock was lost on the run-lock connection")
	// ErrLockWait: the schema migration lock was not obtained in time.
	ErrLockWait = errors.New("the schema migration lock was not obtained in time")
	// ErrRC2Mismatch: the structure is not what 0.8.0-rc2 accepts.
	ErrRC2Mismatch = errors.New("the schema is not the exact 0.8.0-rc2 structure; it is never repaired automatically")
	// ErrOtherSessions: a rollback while other client sessions are connected.
	ErrOtherSessions = errors.New("other client sessions are connected to the database")
	// ErrUnknownID: a rollback names an identifier this binary does not know.
	ErrUnknownID = errors.New("unknown migration id")
	// ErrNotLatest: a rollback names an applied migration that is not the
	// latest applied one of its schema.
	ErrNotLatest = errors.New("the migration is not the latest applied migration of its schema")
	// ErrRollbackRefused: the rollback cannot run in the current state.
	ErrRollbackRefused = errors.New("the rollback is refused")
)

// StatusError is a refusal for one schema.
type StatusError struct {
	Schema string
	Err    error
	// IDs are the migrations concerned (pending, unknown, mismatched, …).
	IDs []string
	// Detail is extra text (verifier findings, SQLSTATE), names only.
	Detail string
	// Hint is the actionable next step.
	Hint string
}

func (e *StatusError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "schema migration %s: %s", e.Schema, e.Err.Error())
	if len(e.IDs) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(e.IDs, ", "))
	}
	if e.Detail != "" {
		b.WriteString(": " + e.Detail)
	}
	if e.Hint != "" {
		b.WriteString("; " + e.Hint)
	}
	return b.String()
}

func (e *StatusError) Unwrap() error { return e.Err }

// WithHint returns err with its hint replaced when it is a *StatusError (the
// caller knows the actionable step better: a web service checking magneticod
// names ingest, a service with automatic migration disabled names the manual
// command). Other errors are returned unchanged.
func WithHint(err error, hint string) error {
	var se *StatusError
	if !errors.As(err, &se) {
		return err
	}
	c := *se
	c.Hint = hint
	return &c
}

// DefaultHint is the hint of a pending or adoption-pending schema.
func DefaultHint(schema string) string {
	return "run `magnetico migrate schema up --schema " + schema + "` with the role that owns the schema"
}

// ManualHint is the hint for a service whose automatic schema migration is
// disabled.
func ManualHint(schema string) string {
	return "automatic schema migration is disabled: run `magnetico migrate schema up --schema " + schema +
		"` with the role that owns the schema, then start again"
}

// StepError is a migration, adoption, initialisation or rollback step that
// failed or whose COMMIT outcome is unknown. Its text is controlled: the
// schema, the identifier, the SQLSTATE and the server's message (never a
// value, never a DSN).
type StepError struct {
	Verb   string // "schema migration" or "schema rollback"
	Schema string
	Step   string // what was done ("migration", "adoption as", …)
	ID     string
	Cause  string // SQLSTATE and message, or the error class
	Err    error
}

func (e *StepError) Error() string {
	if errors.Is(e.Err, ErrCommitOutcomeUnknown) {
		return fmt.Sprintf("%s %s: %s: %s", e.Verb, e.Schema, e.ID, ErrCommitOutcomeUnknown)
	}
	return fmt.Sprintf("%s %s: %s %s failed: %s", e.Verb, e.Schema, e.Step, e.ID, e.Cause)
}

func (e *StepError) Unwrap() error { return e.Err }

// Controlled returns the text of an error produced by this package whose text
// is safe to log (names, identifiers, SQLSTATEs, fixed text), and false for
// any other error (a connection failure can carry a host or user name).
func Controlled(err error) (string, bool) {
	var se *StatusError
	var st *StepError
	var lw *LockWaitError
	var ll *LockLostError
	switch {
	case errors.As(err, &ll): // first: it means the caller must abort
		return ll.Error(), true
	case errors.As(err, &se):
		return se.Error(), true
	case errors.As(err, &st):
		return st.Error(), true
	case errors.As(err, &lw):
		return lw.Error(), true
	case errors.Is(err, ErrUnknownID), errors.Is(err, ErrNotLatest), errors.Is(err, ErrRollbackRefused),
		errors.Is(err, ErrIrreversible), errors.Is(err, ErrOtherSessions):
		return err.Error(), true // built from identifiers and fixed text only
	}
	return "", false
}

// IsFinding reports whether err, returned by a read-only guard or frozen RC2
// verifier, is a finding about the schema (catalog names and definitions)
// rather than a failure to read it. A server error (SQLSTATE), a cancelled or
// expired context and a connection failure are not findings: they are never
// reported as a refusal of the schema, and their text (which can carry a host
// address) never becomes a refusal's detail.
func IsFinding(err error) bool {
	if err == nil {
		return false
	}
	var pe *pgconn.PgError
	var ne net.Error
	switch {
	case errors.As(err, &pe), errors.As(err, &ne),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed),
		pgconn.Timeout(err), pgconn.SafeToRetry(err):
		return false
	}
	return true
}

// LockWaitError: the schema migration lock was not obtained within the bound.
type LockWaitError struct {
	Label  string
	Waited string
	Holder string
}

func (e *LockWaitError) Error() string {
	return fmt.Sprintf("%s: %s (waited %s; %s)", e.Label, ErrLockWait, e.Waited, e.Holder)
}

func (e *LockWaitError) Unwrap() error { return ErrLockWait }

// LockLostError: on a borrowed run-lock connection, SchemaMigrate could not be
// released or was no longer held, or MigrationRun was lost (ErrLockLost).
// Details are fixed text, key names and SQLSTATEs only.
type LockLostError struct {
	Details []string
}

func (e *LockLostError) Error() string {
	return ErrLockLost.Error() + ": " + strings.Join(e.Details, "; ")
}

func (e *LockLostError) Unwrap() error { return ErrLockLost }
