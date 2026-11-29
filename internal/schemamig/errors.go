package schemamig

import (
	"errors"
	"fmt"
	"strings"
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
	// ErrOutOfOrder: a pending migration sorts before the newest applied one.
	ErrOutOfOrder = errors.New("a pending migration sorts before the newest applied one (out of order)")
	// ErrGeneration: the schema-generation marker is not the 0.8.0 one.
	ErrGeneration = errors.New("the schema-generation marker is not the supported 0.8.0 generation")
	// ErrPrivileges: the role may not change the schema.
	ErrPrivileges = errors.New("the database role may not change the schema")
	// ErrCommitOutcomeUnknown: the connection failed while COMMIT was in
	// flight. The outcome is reconciled from history at the next run.
	ErrCommitOutcomeUnknown = errors.New("the connection failed during COMMIT; the outcome is reconciled from history at the next run")
	// ErrLegacyOperationRunning: a legacy data migration operation holds the
	// run lock, so magneticod and magnetico_migration are not changed now.
	ErrLegacyOperationRunning = errors.New("a legacy data migration operation is running on this database; the schema migration is postponed")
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

// ManualHint is the hint for a run that may not write.
func ManualHint(schema string) string {
	return "automatic schema migration is disabled: run `magnetico migrate schema up --schema " + schema +
		"` with the role that owns the schema, then start again"
}
