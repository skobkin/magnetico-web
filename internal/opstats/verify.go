package opstats

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	statsmig "github.com/skobkin/magnetico-web/internal/opstats/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/persistence"
)

// ErrSchemaMissing: magnetico_stats is absent or has no supported version row.
var ErrSchemaMissing = errors.New(
	"the magnetico_stats schema is missing or has an unsupported version; run `magnetico migrate stats-schema-init`")

// ErrSchemaInvalid is matched by every *SchemaInvalidError: the schema has the
// supported version but is not structurally what this release expects.
var ErrSchemaInvalid = errors.New("the magnetico_stats schema is structurally incompatible")

// SchemaInvalidError lists what is wrong with an existing magnetico_stats. The
// schema is never repaired automatically.
type SchemaInvalidError struct{ Details []string }

func (e *SchemaInvalidError) Error() string {
	return "the magnetico_stats schema is structurally incompatible (" + strings.Join(e.Details, "; ") +
		"); it is never repaired automatically: statistics are disposable, drop the schema (`DROP SCHEMA magnetico_stats CASCADE;`) " +
		"and run `magnetico migrate stats-schema-init`"
}

// SchemaInvalidError is reported only for a schema without migration history
// that 0.8.0-rc2 would have refused (it cannot be adopted).

// Is makes errors.Is(err, ErrSchemaInvalid) true.
func (e *SchemaInvalidError) Is(target error) bool { return target == ErrSchemaInvalid }

// DB is the read subset of *pgxpool.Pool and pgx.Tx that the schema check and
// the privilege check need.
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ErrSchemaPending: adoption or migrations of magnetico_stats are pending.
// Ingest of this release applies them at startup; until then statistics are
// disabled (ingest) or shown as pending (web).
var ErrSchemaPending = errors.New("the magnetico_stats schema is being upgraded by ingest; statistics return once ingest runs this release")

// SchemaStatus classifies magnetico_stats against this binary's migrations
// with SELECTs only.
func SchemaStatus(ctx context.Context, db DB) (*schemamig.Report, error) {
	return schemamig.Status(ctx, db, statsmig.Set())
}

// CheckSchema returns nil only when magnetico_stats is up to date. Errors:
// ErrSchemaMissing (absent, or a version marker other than 1),
// ErrSchemaPending (adoption or migrations pending; it wraps the
// *schemamig.StatusError), a *schemamig.StatusError (history from a newer
// release, or changed), or persistence.ErrStorageIO.
func CheckSchema(ctx context.Context, db DB) error {
	rep, err := SchemaStatus(ctx, db)
	if err != nil {
		var se *schemamig.StatusError
		if errors.As(err, &se) {
			return err
		}
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	switch {
	case rep.State == schemamig.StateAbsent:
		return ErrSchemaMissing
	case rep.Generation != "":
		return fmt.Errorf("%w (%s)", ErrSchemaMissing, rep.Generation)
	case rep.State == schemamig.StatePending, rep.State == schemamig.StateAdoptionPending:
		return fmt.Errorf("%w: %w", ErrSchemaPending, rep.Err())
	}
	return rep.Err()
}
