// Package schemamig applies versioned schema migrations to the 0.8.0
// PostgreSQL schemas (docs/wip/10-automatic-schema-migrations-plan.md).
//
// Each schema owns one package of migrations (persistence/migrations,
// internal/ingest/pgqueue/migrations, internal/opstats/migrations,
// internal/web/webschema/migrations, internal/migration/state/migrations).
// A migration is one Go source file `<ID>.go` that registers a Def. The first
// migration of every schema is its frozen 0.8.0-rc2 baseline. The applied
// migrations are recorded in `<schema>.schema_migrations`, one table per
// schema, together with the SHA-256 of each migration's source file.
//
// Terminology (plan §2): a *schema migration* applies pending migrations, a
// *schema rollback* explicitly reverses one named migration, *adoption* records
// the RC2 baseline in an existing RC2 schema, and *schema initialisation*
// creates an absent schema. The legacy data migration (`migrate torrents`, …)
// is a different thing and is not done here.
//
// Every log line starts with "schema migration" or "schema rollback". The SQL
// is ours, and neither data values nor DSNs are logged.
package schemamig

import (
	"context"
	"errors"
	"regexp"

	"github.com/jackc/pgx/v5"
)

// idPattern is the identifier grammar: UTC date and time, two underscores and
// a short snake_case description.
var idPattern = regexp.MustCompile(`^\d{4}_\d{2}_\d{2}_\d{6}__[a-z0-9]+(_[a-z0-9]+)*$`)

// idPatternSQL is idPattern for the history table's CHECK constraint.
const idPatternSQL = `^\d{4}_\d{2}_\d{2}_\d{6}__[a-z0-9]+(_[a-z0-9]+)*$`

// ValidID reports whether id follows YYYY_MM_DD_HHMMSS__short_description.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ErrIrreversible is returned by the Down of an irreversible migration.
var ErrIrreversible = errors.New("the migration is irreversible")

// Migration is one versioned schema migration as the runner sees it.
type Migration interface {
	ID() string                                // YYYY_MM_DD_HHMMSS__short_description
	Description() string                       // one line, shown by status, dry runs and logs
	Up(ctx context.Context, tx pgx.Tx) error   // forward migration, inside the runner's transaction
	Down(ctx context.Context, tx pgx.Tx) error // reverse migration; ErrIrreversible when there is none
	Reversible() bool                          // false for the baselines and irreversible migrations
	DataLoss() string                          // what Down destroys ("" only when Reversible() is false)
}

// Step is the forward or reverse part of a Def. It is built only by the frozen
// helpers SQL, Irreversible and Func. Their behaviour never changes once
// published: a different behaviour needs a new helper with a new name (D12,
// the checksum covers the migration file only).
type Step struct {
	fn           func(ctx context.Context, tx pgx.Tx) error
	irreversible bool
	reason       string
}

// SQL runs the statements in order, inside the runner's transaction. The
// statements are literals in the migration file.
func SQL(statements ...string) Step {
	if len(statements) == 0 {
		return Step{}
	}
	stmts := append([]string(nil), statements...)
	return Step{fn: func(ctx context.Context, tx pgx.Tx) error {
		for _, s := range stmts {
			if _, err := tx.Exec(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}}
}

// Irreversible marks a Down that does not exist. reason is shown when a
// rollback is refused.
func Irreversible(reason string) Step {
	return Step{irreversible: true, reason: reason}
}

// Func is procedural logic defined in the same migration file. It must work
// only through the given transaction.
func Func(fn func(ctx context.Context, tx pgx.Tx) error) Step {
	return Step{fn: fn}
}

func (s Step) empty() bool { return s.fn == nil && !s.irreversible }

// Def declares one migration. Each migration file registers exactly one.
type Def struct {
	ID          string
	Description string
	Up          Step
	Down        Step
	// DataLoss states what Down destroys. It is required for a reversible
	// migration and must be empty for an irreversible one.
	DataLoss string
}

// migration is the validated form of a Def.
type migration struct {
	def      Def
	checksum []byte
}

func (m *migration) ID() string          { return m.def.ID }
func (m *migration) Description() string { return m.def.Description }
func (m *migration) Reversible() bool    { return !m.def.Down.irreversible }
func (m *migration) DataLoss() string    { return m.def.DataLoss }

func (m *migration) Up(ctx context.Context, tx pgx.Tx) error { return m.def.Up.fn(ctx, tx) }

func (m *migration) Down(ctx context.Context, tx pgx.Tx) error {
	if m.def.Down.irreversible {
		return &irreversibleError{reason: m.def.Down.reason}
	}
	return m.def.Down.fn(ctx, tx)
}

// irreversibleReason is the reason given by Irreversible ("" when reversible).
func (m *migration) irreversibleReason() string { return m.def.Down.reason }

type irreversibleError struct{ reason string }

func (e *irreversibleError) Error() string { return ErrIrreversible.Error() + ": " + e.reason }
func (e *irreversibleError) Unwrap() error { return ErrIrreversible }
