package schemamig

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Querier is the read subset of *pgx.Conn, pgx.Tx and *pgxpool.Pool.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// State classifies a schema against this binary's migration list.
type State int

const (
	// StateAbsent: the schema does not exist.
	StateAbsent State = iota
	// StateAdoptionPending: the schema exists without schema_migrations.
	StateAdoptionPending
	// StateCurrent: the history equals the embedded list.
	StateCurrent
	// StatePending: the history is a prefix of the list; the rest is pending.
	StatePending
	// StateRefused: unknown or mismatched history, an invalid history (empty,
	// no baseline, out of order), a wrong generation marker or a guard
	// refusal. Report.Err says which.
	StateRefused
)

func (s State) String() string {
	switch s {
	case StateAbsent:
		return "absent"
	case StateAdoptionPending:
		return "adoption pending"
	case StateCurrent:
		return "up to date"
	case StatePending:
		return "pending"
	default:
		return "refused"
	}
}

// Applied is one row of a schema's history.
type Applied struct {
	ID         string
	Checksum   []byte
	AppliedAt  time.Time
	DurationMS int64
	AppVersion string
	Adopted    bool
}

// Report is the read-only status of one schema.
type Report struct {
	Schema     string
	State      State
	Applied    []Applied
	Pending    []Migration
	Unknown    []string // applied ids this binary does not know
	Mismatched []string // applied ids whose checksum differs
	Invalid    string   // why an existing history is invalid, if it is
	Missing    []string // known ids missing before the newest applied one
	Generation string   // the marker problem, if any
	Guard      error    // the schema's guard refusal (a legacy layout), if any
}

// Latest is the newest applied id ("" when none).
func (r *Report) Latest() string {
	if len(r.Applied) == 0 {
		return ""
	}
	return r.Applied[len(r.Applied)-1].ID
}

// PendingIDs lists the pending identifiers.
func (r *Report) PendingIDs() []string {
	out := make([]string, len(r.Pending))
	for i, m := range r.Pending {
		out[i] = m.ID()
	}
	return out
}

// Err is the refusal for a schema that is not up to date, with the default
// hint. nil means StateCurrent.
func (r *Report) Err() error {
	switch r.State {
	case StateCurrent:
		return nil
	case StateAbsent:
		return &StatusError{Schema: r.Schema, Err: ErrSchemaAbsent}
	case StateAdoptionPending:
		return &StatusError{Schema: r.Schema, Err: ErrAdoptionPending, Hint: DefaultHint(r.Schema)}
	case StatePending:
		return &StatusError{Schema: r.Schema, Err: ErrPending, IDs: r.PendingIDs(), Hint: DefaultHint(r.Schema)}
	}
	switch {
	case r.Guard != nil:
		return &StatusError{Schema: r.Schema, Err: ErrGuard, Detail: r.Guard.Error()}
	case r.Generation != "":
		return &StatusError{Schema: r.Schema, Err: ErrGeneration, Detail: r.Generation}
	case len(r.Unknown) > 0:
		return &StatusError{Schema: r.Schema, Err: ErrUnknownMigration, IDs: r.Unknown}
	case len(r.Mismatched) > 0:
		return &StatusError{Schema: r.Schema, Err: ErrChecksumMismatch, IDs: r.Mismatched}
	default:
		return &StatusError{Schema: r.Schema, Err: ErrInvalidHistory, Detail: r.Invalid,
			Hint: "the history is never repaired automatically; restore the database from a backup or repair the history by hand"}
	}
}

// Status classifies set's schema with SELECTs only. It never takes a lock and
// works with a role that holds only USAGE on the schema and SELECT on its
// schema_migrations table. A missing privilege is returned as an error naming
// it.
func Status(ctx context.Context, q Querier, set *Set) (*Report, error) {
	schema := set.Schema()
	rep := &Report{Schema: schema}
	if g := set.spec.Guard; g != nil {
		if err := g(ctx, q); err != nil {
			// Only a finding refuses the schema; a failure to read it (an
			// SQLSTATE, a cancelled context, a broken connection) is an error.
			if !IsFinding(err) {
				return nil, err
			}
			rep.State, rep.Guard = StateRefused, err
			return rep, nil
		}
	}
	var hasSchema, hasHistory bool
	// Catalog reads need no privilege on the schema itself.
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1),
EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = $1 AND c.relname = 'schema_migrations' AND c.relkind = 'r')`, schema).Scan(&hasSchema, &hasHistory); err != nil {
		return nil, err
	}
	switch {
	case !hasSchema:
		rep.State = StateAbsent
		return rep, nil
	case !hasHistory:
		rep.State = StateAdoptionPending
		rep.Pending = set.Migrations()[1:]
		return rep, nil
	}

	// Bytewise order, as the set is sorted: under the database collation two
	// identifiers with the same timestamp could sort differently, and the
	// newest applied one (Latest, rollback order, the prefix check) would be
	// another one than the set's.
	rows, err := q.Query(ctx, `SELECT id, checksum, applied_at, duration_ms, app_version, adopted
FROM `+schema+`.schema_migrations ORDER BY id COLLATE "C"`)
	if err != nil {
		return nil, privilegeHint(schema, err)
	}
	applied, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Applied, error) {
		var a Applied
		err := r.Scan(&a.ID, &a.Checksum, &a.AppliedAt, &a.DurationMS, &a.AppVersion, &a.Adopted)
		return a, err
	})
	if err != nil {
		return nil, privilegeHint(schema, err)
	}
	rep.Applied = applied

	if m := set.spec.Marker; m.Query != "" {
		rows, err := q.Query(ctx, m.Query)
		var vals []int64
		if err == nil {
			vals, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		}
		var pe *pgconn.PgError
		switch {
		case err != nil && errors.As(err, &pe) && pe.Code == "42501":
			return nil, privilegeHint(schema, err)
		case err != nil && !markerFinding(err):
			// A failure to read the marker (a lost connection, an expired
			// context, the server's state) says nothing about the schema.
			return nil, err
		case err != nil:
			rep.Generation = "the generation marker cannot be read"
		case len(vals) != 1 || vals[0] != m.Want:
			rep.Generation = fmt.Sprintf("marker rows %v, want [%d]", vals, m.Want)
		}
	}

	appliedSet := map[string]bool{}
	for _, a := range applied {
		appliedSet[a.ID] = true
		m, ok := set.byID[a.ID]
		switch {
		case !ok:
			rep.Unknown = append(rep.Unknown, a.ID)
		case !bytes.Equal(m.checksum, a.Checksum):
			rep.Mismatched = append(rep.Mismatched, a.ID)
		}
	}
	latest := rep.Latest()
	for _, m := range set.list {
		if appliedSet[m.def.ID] {
			continue
		}
		if m.def.ID < latest {
			rep.Missing = append(rep.Missing, m.def.ID)
		}
		rep.Pending = append(rep.Pending, m)
	}
	base := set.list[0].def.ID
	switch {
	case len(applied) == 0:
		rep.Invalid = "the history is empty"
	case !appliedSet[base]:
		rep.Invalid = "the baseline " + base + " is not recorded"
	case len(rep.Missing) > 0:
		rep.Invalid = "not a prefix of this binary's migrations: " + strings.Join(rep.Missing, ", ") + " is missing before " + latest
	}
	switch {
	case rep.Generation != "" || len(rep.Unknown) > 0 || len(rep.Mismatched) > 0 || rep.Invalid != "":
		rep.State = StateRefused
	case len(rep.Pending) > 0:
		rep.State = StatePending
	default:
		rep.State = StateCurrent
	}
	return rep, nil
}

// markerFinding reports whether err, from reading the generation marker, is a
// finding about the marker: its table or column is absent or of another type
// (an SQLSTATE of class 42 or 22, or a value that does not scan as an
// integer). Any other error (a connection failure, a cancelled or expired
// context, another server error) is a failure to read it.
func markerFinding(err error) bool {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Severity == "ERROR" && (strings.HasPrefix(pe.Code, "42") || strings.HasPrefix(pe.Code, "22"))
	}
	return IsFinding(err)
}

// ReadOnlyBeginner is what StatusReadOnly needs (*pgxpool.Pool, *pgx.Conn).
type ReadOnlyBeginner interface {
	BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
}

// StatusReadOnly runs Status in a READ ONLY transaction.
func StatusReadOnly(ctx context.Context, db ReadOnlyBeginner, set *Set) (*Report, error) {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return Status(ctx, tx, set)
}

// RequireCurrent returns nil only when set's schema is up to date. A pending
// or adoption-pending schema's error carries hint (DefaultHint when "").
func RequireCurrent(ctx context.Context, db ReadOnlyBeginner, set *Set, hint string) error {
	rep, err := StatusReadOnly(ctx, db, set)
	if err != nil {
		return err
	}
	err = rep.Err()
	if err != nil && hint != "" && (rep.State == StatePending || rep.State == StateAdoptionPending) {
		return WithHint(err, hint)
	}
	return err
}

func privilegeHint(schema string, err error) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "42501" {
		return &StatusError{Schema: schema, Err: ErrPrivileges,
			Detail: "reading the migration history needs USAGE on schema " + schema + " and SELECT on " + schema + ".schema_migrations"}
	}
	return err
}
