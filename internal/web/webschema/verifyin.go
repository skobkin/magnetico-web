package webschema

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	webmig "github.com/skobkin/magnetico-web/internal/web/webschema/migrations"
	"github.com/skobkin/magnetico-web/persistence"
)

// CheckIn checks, inside the caller's transaction, that magnetico_web is up to
// date with this binary's migrations. It only reads.
//
//   - ErrWebSchemaMissing: the schema or its web_version table is absent;
//   - ErrWebSchemaUnsupported (a *StateError): a schema without migration
//     history that is not exactly the 0.8.0-rc2 structure;
//   - a *schemamig.StatusError: adoption or migrations pending, unknown or
//     mismatched history (a newer release).
func CheckIn(ctx context.Context, tx pgx.Tx) error {
	set := webmig.Set()
	rep, err := schemamig.Status(ctx, tx, set)
	if err != nil {
		var se *schemamig.StatusError
		if errors.As(err, &se) {
			return err
		}
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	switch rep.State {
	case schemamig.StateAbsent:
		return ErrWebSchemaMissing
	case schemamig.StateAdoptionPending:
		if err := adoptable(ctx, tx); err != nil {
			return err
		}
	}
	return rep.Err()
}

// adoptable runs the frozen RC2 verifier on a schema without history: a
// schema that is not exactly RC2 is refused with its findings (names only).
func adoptable(ctx context.Context, tx pgx.Tx) error {
	var hasVersion bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'magnetico_web' AND c.relname = 'web_version')`).Scan(&hasVersion); err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	if !hasVersion {
		return ErrWebSchemaMissing
	}
	if err := webmig.Set().Spec().VerifyRC2(ctx, tx, schemamig.RC2Adopt); err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) {
			return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
		}
		return &StateError{Err: ErrWebSchemaUnsupported, Details: []string{err.Error()}}
	}
	return nil
}
