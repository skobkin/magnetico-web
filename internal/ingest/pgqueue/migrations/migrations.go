// Package migrations holds the versioned schema migrations of the magnetico_ingest schema (the ingest queue and the crawler registry).
//
// Each migration is one file named after its identifier
// (YYYY_MM_DD_HHMMSS__short_description.go) that registers one schemamig.Def.
// The first one is the frozen 0.8.0-rc2 baseline. Published migration files
// are immutable, including comments: their SHA-256 is recorded in the
// schema's history and pinned in checksums.txt. A migration file may refer
// only to itself, the standard library, pgx and the schemamig helpers Def,
// SQL, Irreversible and Func (internal/repocheck enforces it).
package migrations

import (
	"embed"
	"sync"

	"github.com/skobkin/magnetico-web/internal/advisory"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

// Schema is the PostgreSQL schema these migrations belong to.
const Schema = "magnetico_ingest"

// Baseline is the identifier of the schema's frozen 0.8.0-rc2 baseline.
const Baseline = "2026_11_28_161112__rc2_baseline_magnetico_ingest"

// sources are the migration files themselves: their bytes are the checksums.
//
//go:embed 2*.go
var sources embed.FS

var defs []schemamig.Def

// register is called by every migration file.
func register(d schemamig.Def) struct{} {
	defs = append(defs, d)
	return struct{}{}
}

var set = sync.OnceValue(func() *schemamig.Set {
	return schemamig.MustNewSet(schemamig.Spec{
		Schema:    Schema,
		Baseline:  Baseline,
		TxLocks:   []int64{advisory.IngestSchemaInit},
		Marker:    schemamig.Marker{Query: `SELECT version::bigint FROM magnetico_ingest.ingest_version`, Want: 1},
		VerifyRC2: verifyRC2,
	}, sources, defs)
})

// Set returns the validated, ordered migration list of magnetico_ingest.
func Set() *schemamig.Set { return set() }
