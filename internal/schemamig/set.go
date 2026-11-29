package schemamig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// schemaNamePattern restricts schema names to what is safe to splice into SQL.
var schemaNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// RC2Mode tells a frozen RC2 verifier what it is checking.
type RC2Mode int

const (
	// RC2Adopt is adoption (plan §5): the schema has no history table yet and
	// must be exactly what 0.8.0-rc2 accepts.
	RC2Adopt RC2Mode = iota
	// RC2IgnoreHistory is the first check of a history removal (plan §12):
	// every object other than schema_migrations must be the RC2 structure.
	RC2IgnoreHistory
)

// Marker is the schema-generation marker check (D2): Query returns the
// marker's version rows, and exactly one row equal to Want is accepted.
type Marker struct {
	Query string
	Want  int64
}

// Spec describes one schema.
type Spec struct {
	// Schema is the PostgreSQL schema name.
	Schema string
	// Baseline is the identifier of the schema's frozen 0.8.0-rc2 baseline,
	// which must be its first migration.
	Baseline string
	// TxLocks are the transaction-scoped advisory keys every migration and
	// rollback transaction of this schema takes (internal/advisory).
	TxLocks []int64
	// RunLocked marks the schemas a legacy data migration operation writes or
	// reads structurally (magneticod, magnetico_migration): their migrations
	// and rollbacks also hold MigrationRun (plan §6).
	RunLocked bool
	// Marker is the generation marker checked for a schema with history.
	Marker Marker
	// Guard, when set, runs before every classification and refuses a state
	// that must never be touched (magneticod: a legacy magnetico layout).
	Guard func(ctx context.Context, q Querier) error
	// VerifyRC2 is the frozen copy of the 0.8.0-rc2 structural verifier
	// (plan §4). It only reads, inside the given transaction.
	VerifyRC2 func(ctx context.Context, tx pgx.Tx, mode RC2Mode) error
}

// Set is the validated, ordered migration list of one schema.
type Set struct {
	spec Spec
	list []*migration
	byID map[string]*migration
}

// NewSet validates defs against the embedded migration sources: one file
// `<ID>.go` per Def and no other file, identifiers in the documented grammar,
// unique, sorted, the baseline first and irreversible, one-line descriptions,
// and a data-loss statement exactly for the reversible migrations. The
// checksum of each migration is the SHA-256 of its source file after CRLF →
// LF normalisation.
func NewSet(spec Spec, sources fs.FS, defs []Def) (*Set, error) {
	if !schemaNamePattern.MatchString(spec.Schema) {
		return nil, fmt.Errorf("schemamig: invalid schema name %q", spec.Schema)
	}
	s := &Set{spec: spec, byID: map[string]*migration{}}
	for _, d := range defs {
		if !ValidID(d.ID) {
			return nil, fmt.Errorf("schemamig: %s: invalid migration id %q", spec.Schema, d.ID)
		}
		if _, dup := s.byID[d.ID]; dup {
			return nil, fmt.Errorf("schemamig: %s: duplicate migration id %s", spec.Schema, d.ID)
		}
		if d.Description == "" || strings.ContainsAny(d.Description, "\r\n") {
			return nil, fmt.Errorf("schemamig: %s: %s needs a one-line description", spec.Schema, d.ID)
		}
		if d.Up.fn == nil {
			return nil, fmt.Errorf("schemamig: %s: %s has no Up", spec.Schema, d.ID)
		}
		if d.Down.empty() {
			return nil, fmt.Errorf("schemamig: %s: %s has no Down (use schemamig.Irreversible)", spec.Schema, d.ID)
		}
		switch {
		case d.Down.irreversible && d.Down.reason == "":
			return nil, fmt.Errorf("schemamig: %s: %s: Irreversible needs a reason", spec.Schema, d.ID)
		case d.Down.irreversible && d.DataLoss != "":
			return nil, fmt.Errorf("schemamig: %s: %s is irreversible and must not state DataLoss", spec.Schema, d.ID)
		case !d.Down.irreversible && d.DataLoss == "":
			return nil, fmt.Errorf("schemamig: %s: %s is reversible and must state DataLoss", spec.Schema, d.ID)
		}
		raw, err := fs.ReadFile(sources, d.ID+".go")
		if err != nil {
			return nil, fmt.Errorf("schemamig: %s: %s has no embedded source file %s.go", spec.Schema, d.ID, d.ID)
		}
		sum := sha256.Sum256(bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n")))
		m := &migration{def: d, checksum: sum[:]}
		s.byID[d.ID] = m
		s.list = append(s.list, m)
	}
	sort.Slice(s.list, func(i, j int) bool { return s.list[i].def.ID < s.list[j].def.ID })

	files, err := fs.Glob(sources, "*.go")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if _, ok := s.byID[strings.TrimSuffix(f, ".go")]; ok {
			continue
		}
		// go:embed ignores build constraints: a build-constrained migration
		// (the test-only synthetic ones) is registered only by the builds
		// that compile it, and ignored by the others.
		raw, err := fs.ReadFile(sources, f)
		if err == nil && bytes.HasPrefix(raw, []byte("//go:build ")) {
			continue
		}
		return nil, fmt.Errorf("schemamig: %s: embedded file %s is not registered", spec.Schema, f)
	}
	if len(s.list) == 0 || s.list[0].def.ID != spec.Baseline {
		return nil, fmt.Errorf("schemamig: %s: the first migration must be the baseline %s", spec.Schema, spec.Baseline)
	}
	if s.list[0].Reversible() {
		return nil, fmt.Errorf("schemamig: %s: the baseline must be irreversible", spec.Schema)
	}
	return s, nil
}

// MustNewSet is NewSet for package-level construction: an invalid list is a
// programming error that the package's own tests catch.
func MustNewSet(spec Spec, sources fs.FS, defs []Def) *Set {
	s, err := NewSet(spec, sources, defs)
	if err != nil {
		panic(err)
	}
	return s
}

// Schema is the schema name.
func (s *Set) Schema() string { return s.spec.Schema }

// Spec returns the schema description.
func (s *Set) Spec() Spec { return s.spec }

// Migrations returns the ordered list (the baseline first).
func (s *Set) Migrations() []Migration {
	out := make([]Migration, len(s.list))
	for i, m := range s.list {
		out[i] = m
	}
	return out
}

// Lookup returns the migration with the given id.
func (s *Set) Lookup(id string) (Migration, bool) {
	m, ok := s.byID[id]
	if !ok {
		return nil, false
	}
	return m, true
}

// Through returns the set truncated after id: the list an older binary had
// (status, tests). false when id is not in the set.
func (s *Set) Through(id string) (*Set, bool) {
	if _, ok := s.byID[id]; !ok {
		return nil, false
	}
	t := &Set{spec: s.spec, byID: map[string]*migration{}}
	for _, m := range s.list {
		t.list = append(t.list, m)
		t.byID[m.def.ID] = m
		if m.def.ID == id {
			break
		}
	}
	return t, true
}

// Checksum returns the SHA-256 of the migration's source file (nil if unknown).
func (s *Set) Checksum(id string) []byte {
	if m, ok := s.byID[id]; ok {
		return append([]byte(nil), m.checksum...)
	}
	return nil
}

// Registry maps every migration identifier of this binary to its schema
// (D14: identifiers are unique across all schemas).
type Registry struct {
	sets  []*Set
	owner map[string]*Set
}

// NewRegistry refuses a schema registered twice and an identifier used by two
// schemas.
func NewRegistry(sets ...*Set) (*Registry, error) {
	r := &Registry{owner: map[string]*Set{}}
	seen := map[string]bool{}
	for _, s := range sets {
		if seen[s.Schema()] {
			return nil, fmt.Errorf("schemamig: schema %s is registered twice", s.Schema())
		}
		seen[s.Schema()] = true
		for _, m := range s.list {
			if other, dup := r.owner[m.def.ID]; dup {
				return nil, fmt.Errorf("schemamig: migration id %s is used by %s and %s", m.def.ID, other.Schema(), s.Schema())
			}
			r.owner[m.def.ID] = s
		}
		r.sets = append(r.sets, s)
	}
	return r, nil
}

// Sets returns the registered sets in registration order.
func (r *Registry) Sets() []*Set { return append([]*Set(nil), r.sets...) }

// Set returns the set of the named schema, or nil.
func (r *Registry) Set(schema string) *Set {
	for _, s := range r.sets {
		if s.Schema() == schema {
			return s
		}
	}
	return nil
}

// Lookup resolves an identifier to its owning schema's set and migration.
func (r *Registry) Lookup(id string) (*Set, Migration, bool) {
	s, ok := r.owner[id]
	if !ok {
		return nil, nil, false
	}
	m, _ := s.Lookup(id)
	return s, m, true
}
