// Package schemacatalog is test support around schemamig's normalised catalog
// snapshots: the frozen RC2 catalog snapshots (testdata/rc2_catalog_<schema>.json)
// were captured with it once, and the baseline tests compare a schema created
// from the baseline alone with them. The capture itself lives in schemamig,
// where adoption uses the same queries for its structural comparison.
package schemacatalog

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

// Catalog is the normalised snapshot. Every list is sorted.
type Catalog = schemamig.Catalog

// Exclude lists relations left out of the snapshot (schema_migrations, so
// that a migrated schema can be compared with an RC2 one).
type Exclude map[string]bool

// Capture reads the snapshot of schema, row digests included, in one
// read-only transaction.
func Capture(ctx context.Context, conn *pgx.Conn, schema string, exclude Exclude) (*Catalog, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	return schemamig.CaptureCatalog(ctx, tx, schema, exclude, true)
}

// Parse reads a snapshot written by Catalog.JSON.
func Parse(b []byte) (*Catalog, error) { return schemamig.ParseCatalog(b) }

// Diff lists the lines present in only one of the snapshots ("- want", "+ got").
func Diff(want, got *Catalog) []string { return schemamig.DiffCatalogs(want, got) }
