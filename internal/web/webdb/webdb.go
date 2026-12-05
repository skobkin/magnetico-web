// Package webdb is the production database backend of the web service: its
// own bounded pgx pool, the read-only startup verification and the
// readiness ping. It creates, alters and migrates nothing.
package webdb

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/internal/web/webschema"
	"github.com/skobkin/magnetico-web/persistence"
)

// Re-exported so callers need only this package: the failure classes of the
// startup verification.
var (
	// ErrWebSchemaMissing: the magnetico_web schema (created by
	// `magnetico migrate web-schema-init`) or its version table is absent.
	ErrWebSchemaMissing = webschema.ErrWebSchemaMissing
	// ErrWebSchemaUnsupported: a schema without migration history that is
	// not exactly the 0.8.0-rc2 structure (it cannot be adopted).
	ErrWebSchemaUnsupported = webschema.ErrWebSchemaUnsupported
	// ErrWebPrivileges: the database role lacks a required privilege.
	ErrWebPrivileges = webschema.ErrWebPrivileges
)

// Backend is a pgx pool plus the verification logic.
type Backend struct {
	pool *pgxpool.Pool
}

// Option changes the pool's configuration before Open builds it.
type Option func(*pgxpool.Config)

// WithAfterConnect has each new connection prepared by hook (pgxpool's
// AfterConnect); a nil hook prepares nothing.
func WithAfterConnect(hook func(context.Context, *pgx.Conn) error) Option {
	return func(c *pgxpool.Config) { c.AfterConnect = hook }
}

// Open connects with an explicit pool limit and pings. Errors are wrapped
// with persistence.ErrStorageIO and never echo the URL.
func Open(ctx context.Context, rawURL string, maxConns int, opts ...Option) (*Backend, error) {
	cfg, err := pgxpool.ParseConfig(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid database URL", persistence.ErrStorageIO)
	}
	cfg.MaxConns = int32(maxConns)
	for _, opt := range opts {
		opt(cfg)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	return &Backend{pool: pool}, nil
}

// MagneticodHint is the actionable step when the torrent schema is behind the
// web service: magneticod belongs to ingest (D5, plan §11).
const MagneticodHint = "magneticod belongs to ingest: start ingest of this release (it adopts and migrates " +
	"magneticod at startup) or run `magnetico migrate schema up --schema magneticod`; the web service exits " +
	"and its restart policy retries"

// Verify is the read-only startup check. In order:
//
//  1. the role can read the torrent schema (ErrWebPrivileges names what is
//     missing, so a missing grant is a controlled failure, not a raw driver
//     error);
//  2. the torrent schema is up to date (persistence.CheckSchema: no legacy
//     shape, pg_trgm, the migration history), with a hint that names ingest;
//  3. the magnetico_web schema is up to date and the role holds the runtime
//     privileges (webschema.Check).
//
// It never creates, alters or migrates anything.
func (b *Backend) Verify(ctx context.Context) error {
	if err := webschema.VerifyTorrentPrivileges(ctx, b.pool); err != nil {
		return err
	}
	if err := persistence.CheckSchema(ctx, b.pool); err != nil {
		if errors.Is(err, schemamig.ErrPending) || errors.Is(err, schemamig.ErrAdoptionPending) {
			return schemamig.WithHint(err, MagneticodHint)
		}
		return err
	}
	return webschema.Check(ctx, b.pool, webschema.Runtime)
}

// Pool exposes the pool to the stores built on it (accounts). The backend
// still owns it: Close closes it.
func (b *Backend) Pool() *pgxpool.Pool { return b.pool }

// Ping implements the readiness check.
func (b *Backend) Ping(ctx context.Context) error { return b.pool.Ping(ctx) }

// Close closes the pool (it waits for acquired connections).
func (b *Backend) Close() { b.pool.Close() }

// OpenOperator opens a small pool (two connections) for the administrator
// CLI and checks, read-only, that the magnetico_web schema is up to date and
// that the role holds the operator privileges (webschema.Operator). The caller closes the pool. Errors never echo the URL.
func OpenOperator(ctx context.Context, rawURL string) (*pgxpool.Pool, error) {
	b, err := Open(ctx, rawURL, 2)
	if err != nil {
		return nil, err
	}
	if err := webschema.Check(ctx, b.pool, webschema.Operator); err != nil {
		b.Close()
		return nil, err
	}
	return b.pool, nil
}
