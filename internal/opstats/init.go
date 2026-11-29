package opstats

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	statsmig "github.com/skobkin/magnetico-web/internal/opstats/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/persistence"
)

// InitSchema is InitSchemaWith without progress lines.
func InitSchema(ctx context.Context, dsn string) error {
	return InitSchemaWith(ctx, dsn, schemamig.Options{})
}

// InitSchemaWith is schema initialisation of magnetico_stats (`migrate
// stats-schema-init`): non-destructive and idempotent. It requires an
// up-to-date magneticod schema, refuses (read-only) a schema without
// migration history that 0.8.0-rc2 would not have accepted, and lets the
// schema migration runner create an absent schema, adopt an RC2 one or apply
// pending migrations. An existing schema is never repaired.
func InitSchemaWith(ctx context.Context, dsn string, o schemamig.Options) error {
	store, err := persistence.MakeDatabase(ctx, dsn)
	if err != nil {
		return err
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	err = adoptionCandidate(ctx, pool)
	pool.Close()
	if err != nil {
		return err
	}
	o.Create = true
	_, err = schemamig.Migrate(ctx, dsn, []*schemamig.Set{statsmig.Set()}, o)
	return err
}

// adoptionCandidate refuses, read-only, what the runner must not touch: a
// history from a newer release, a wrong version marker, or a schema without
// history that is not exactly the 0.8.0-rc2 structure.
func adoptionCandidate(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// Read before CheckSchema: a marker read that fails there aborts the
	// transaction, and no query could follow it.
	var present bool
	if qerr := tx.QueryRow(ctx, `SELECT to_regnamespace($1) IS NOT NULL`, SchemaName).Scan(&present); qerr != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, qerr)
	}
	err = CheckSchema(ctx, tx)
	switch {
	case err == nil, errors.Is(err, ErrSchemaPending) && !errors.Is(err, schemamig.ErrAdoptionPending):
		return nil
	case errors.Is(err, ErrSchemaMissing):
		if !present {
			return nil // absent: created by the runner
		}
		return err
	case errors.Is(err, schemamig.ErrAdoptionPending):
		// RC2 reported a missing or wrong version row as a missing schema.
		var versions []int32
		var hasVersion bool
		if qerr := tx.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, SchemaName+".stats_version").Scan(&hasVersion); qerr != nil {
			return fmt.Errorf("%w: %w", persistence.ErrStorageIO, qerr)
		}
		if hasVersion {
			rows, qerr := tx.Query(ctx, `SELECT version FROM `+SchemaName+`.stats_version`)
			if qerr != nil {
				return fmt.Errorf("%w: %w", persistence.ErrStorageIO, qerr)
			}
			if versions, qerr = pgx.CollectRows(rows, pgx.RowTo[int32]); qerr != nil {
				return fmt.Errorf("%w: %w", persistence.ErrStorageIO, qerr)
			}
		}
		if len(versions) != 1 || versions[0] != SchemaVersion {
			return fmt.Errorf("%w (found versions %v)", ErrSchemaMissing, versions)
		}
		if verr := statsmig.Set().Spec().VerifyRC2(ctx, tx, schemamig.RC2Adopt); verr != nil {
			if !schemamig.IsFinding(verr) {
				return fmt.Errorf("%w: %w", persistence.ErrStorageIO, verr)
			}
			return &SchemaInvalidError{Details: []string{verr.Error()}}
		}
		return nil
	}
	return err
}
