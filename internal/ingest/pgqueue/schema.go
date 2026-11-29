// Package pgqueue is the server-side durable ingest queue
// (docs/specs/crawler-ingest-delivery-v1.md §6): the magnetico_ingest
// PostgreSQL schema, all-or-nothing admission with a transactional byte
// quota, quarantine, and the single sequential consumer.
//
// Table names deliberately avoid torrents/files/torrent_file_blobs/
// schema_version: persistence treats such tables in ANY schema as legacy
// markers.
package pgqueue

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	queuemig "github.com/skobkin/magnetico-web/internal/ingest/pgqueue/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/persistence"
)

// SchemaVersion is the only accepted magnetico_ingest.ingest_version row.
const SchemaVersion = 1

// FormatRecordV1 is the payload format code of record v1 JSON.
const FormatRecordV1 = 1

// ErrSchemaMissing reports that magnetico_ingest is absent or not exactly
// the expected version.
var ErrSchemaMissing = errors.New(
	"the magnetico_ingest schema is missing or has an unsupported version; run `magnetico migrate ingest-schema-init`")

// ReinitHint names the manual steps for an unreleased development schema that
// predates a structural change (a schema without migration history that
// 0.8.0-rc2 would have refused). Such a schema is never repaired: operators
// reinitialise it explicitly (UPGRADE.md). Released schemas are upgraded by
// the versioned migrations in ./migrations.
const ReinitHint = "reinitialise the development schema by hand: stop ingest, run " +
	"`DROP SCHEMA magnetico_ingest CASCADE;` (records acknowledged but not yet processed are lost), " +
	"then `magnetico migrate ingest-schema-init` and `magnetico ingest crawler add <name>` (see UPGRADE.md)"

// ErrSchemaInvalid is matched by every *SchemaInvalidError: the schema has
// the supported version but is not structurally what this release expects.
var ErrSchemaInvalid = errors.New("the magnetico_ingest schema is structurally incompatible")

// SchemaInvalidError lists what is wrong with an existing magnetico_ingest.
type SchemaInvalidError struct{ Details []string }

func (e *SchemaInvalidError) Error() string {
	return "the magnetico_ingest schema is structurally incompatible (" + strings.Join(e.Details, "; ") +
		"); it is never repaired or upgraded automatically: " + ReinitHint
}

// Is makes errors.Is(err, ErrSchemaInvalid) true.
func (e *SchemaInvalidError) Is(target error) bool { return target == ErrSchemaInvalid }

// InitSchema is InitSchemaWith without progress lines.
func InitSchema(ctx context.Context, dsn string) error {
	return InitSchemaWith(ctx, dsn, schemamig.Options{})
}

// InitSchemaWith is schema initialisation of magnetico_ingest (`migrate
// ingest-schema-init`): non-destructive and idempotent. It requires an
// up-to-date magneticod schema, refuses (read-only) a schema without
// migration history that 0.8.0-rc2 would not have accepted, and then lets the
// schema migration runner create an absent schema, adopt an RC2 one or apply
// pending migrations.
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
	err = CheckSchema(ctx, pool)
	pool.Close()
	switch {
	case err == nil, errors.Is(err, schemamig.ErrSchemaAbsent), errors.Is(err, schemamig.ErrAdoptionPending),
		errors.Is(err, schemamig.ErrPending):
	default:
		return err
	}
	o.Create = true
	_, err = schemamig.Migrate(ctx, dsn, []*schemamig.Set{queuemig.Set()}, o)
	return err
}

// CheckSchema is the read-only startup check of magnetico_ingest: the
// migration history equals this binary's list. A schema without history must
// be what 0.8.0-rc2 accepted (the version row and the crawler registry);
// then adoption is pending. Errors: ErrSchemaMissing (absent, or a version
// marker other than 1), ErrSchemaInvalid (a schema without history that RC2
// would have refused), a *schemamig.StatusError (adoption or migrations
// pending, unknown or mismatched history), or persistence.ErrStorageIO. An
// absent schema is reported as ErrSchemaMissing wrapping
// schemamig.ErrSchemaAbsent.
func CheckSchema(ctx context.Context, db schemamig.ReadOnlyBeginner) error {
	tx, err := db.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	rep, err := schemamig.Status(ctx, tx, queuemig.Set())
	if err != nil {
		var se *schemamig.StatusError
		if errors.As(err, &se) {
			return err
		}
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	switch {
	case rep.State == schemamig.StateAbsent:
		return fmt.Errorf("%w: %w", ErrSchemaMissing, schemamig.ErrSchemaAbsent)
	case rep.Generation != "":
		return fmt.Errorf("%w (%s)", ErrSchemaMissing, rep.Generation)
	case rep.State == schemamig.StateAdoptionPending:
		var versions []int32
		var present bool
		if err := tx.QueryRow(ctx, `SELECT to_regclass('magnetico_ingest.ingest_version') IS NOT NULL`).Scan(&present); err != nil {
			return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
		}
		if present {
			rows, err := tx.Query(ctx, `SELECT version FROM magnetico_ingest.ingest_version`)
			if err != nil {
				return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
			}
			if versions, err = pgx.CollectRows(rows, pgx.RowTo[int32]); err != nil {
				return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
			}
		}
		if len(versions) != 1 || versions[0] != SchemaVersion {
			return fmt.Errorf("%w (found versions %v)", ErrSchemaMissing, versions)
		}
		if err := queuemig.Set().Spec().VerifyRC2(ctx, tx, schemamig.RC2Adopt); err != nil {
			var pe *pgconn.PgError
			if errors.As(err, &pe) {
				return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
			}
			return &SchemaInvalidError{Details: []string{err.Error()}}
		}
	}
	return rep.Err()
}
