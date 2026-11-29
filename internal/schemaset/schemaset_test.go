package schemaset

import (
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/schemamig"
)

func TestAllInTheFixedOrder(t *testing.T) {
	var names []string
	for _, s := range All() {
		names = append(names, s.Schema())
	}
	if got := strings.Join(names, ","); got != "magneticod,magnetico_ingest,magnetico_stats,magnetico_web,magnetico_migration" {
		t.Fatal(got)
	}
	if Lookup("magnetico_web") == nil || Lookup("public") != nil {
		t.Fatal("Lookup")
	}
}

// Identifiers are unique across every schema (D14): the registry of this
// binary refuses a duplicate, and every id resolves to its owning schema.
func TestIdentifiersAreUniqueAcrossAllSchemas(t *testing.T) {
	seen := map[string]string{}
	for _, s := range All() {
		for _, m := range s.Migrations() {
			if other, dup := seen[m.ID()]; dup {
				t.Errorf("%s is used by %s and %s", m.ID(), other, s.Schema())
			}
			seen[m.ID()] = s.Schema()
		}
	}
	reg := Registry()
	for id, schema := range seen {
		s, _, ok := reg.Lookup(id)
		if !ok || s.Schema() != schema {
			t.Errorf("%s does not resolve to %s", id, schema)
		}
	}
	if _, err := schemamig.NewRegistry(append(All(), All()[0])...); err == nil {
		t.Fatal("a schema registered twice was accepted")
	}
}

// The test-only synthetic migrations (build tag schemamig_synthetic) are never
// part of a build without the tag, which is every release build.
func TestNoSyntheticMigrationWithoutTheTag(t *testing.T) {
	for _, s := range All() {
		for _, m := range s.Migrations() {
			if strings.Contains(m.ID(), "synthetic") {
				t.Errorf("%s: %s is compiled into an untagged build", s.Schema(), m.ID())
			}
		}
	}
}
