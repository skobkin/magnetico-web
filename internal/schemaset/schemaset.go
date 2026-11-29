// Package schemaset gathers the migration sets of every 0.8.0 schema into
// one registry (D14: identifiers are unique across all schemas, and an
// identifier's owning schema comes from here).
package schemaset

import (
	"sync"

	pgqueuemig "github.com/skobkin/magnetico-web/internal/ingest/pgqueue/migrations"
	statemig "github.com/skobkin/magnetico-web/internal/migration/state/migrations"
	opstatsmig "github.com/skobkin/magnetico-web/internal/opstats/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	webmig "github.com/skobkin/magnetico-web/internal/web/webschema/migrations"
	torrentmig "github.com/skobkin/magnetico-web/persistence/migrations"
)

// All returns every schema's set in the fixed order of `migrate schema up`:
// magneticod, magnetico_ingest, magnetico_stats, magnetico_web,
// magnetico_migration.
func All() []*schemamig.Set {
	return []*schemamig.Set{torrentmig.Set(), pgqueuemig.Set(), opstatsmig.Set(), webmig.Set(), statemig.Set()}
}

var registry = sync.OnceValue(func() *schemamig.Registry {
	r, err := schemamig.NewRegistry(All()...)
	if err != nil {
		panic(err) // a duplicate identifier: TestIdentifiersAreUniqueAcrossAllSchemas
	}
	return r
})

// Registry maps every migration identifier of this binary to its schema.
func Registry() *schemamig.Registry { return registry() }

// Lookup returns the named schema's set, or nil.
func Lookup(schema string) *schemamig.Set { return Registry().Set(schema) }
