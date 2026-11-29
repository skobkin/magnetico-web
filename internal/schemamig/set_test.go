package schemamig

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestValidID(t *testing.T) {
	good := []string{
		"2026_11_28_161112__rc2_baseline_magneticod",
		"2026_12_05_120000__add_crawler_telemetry",
		"2027_01_01_000000__x",
		"2027_01_01_000000__a1_b2",
	}
	for _, id := range good {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false, want true", id)
		}
	}
	bad := []string{
		"", "2026_11_28_161112", "2026_11_28_161112_x", "2026_11_28_161112__",
		"2026_11_28_161112__Add", "2026_11_28_161112__add-x", "2026_11_28_161112__add__x",
		"2026_11_28_161112__add_", "2026_11_28_16111__x", "26_11_28_161112__x",
		"2026_11_28_161112__x\n", " 2026_11_28_161112__x",
	}
	for _, id := range bad {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true, want false", id)
		}
	}
}

func src(ids ...string) fstest.MapFS {
	m := fstest.MapFS{}
	for _, id := range ids {
		m[id+".go"] = &fstest.MapFile{Data: []byte("package migrations // " + id + "\r\n")}
	}
	return m
}

const (
	base = "2026_11_28_161112__rc2_baseline_test"
	m2   = "2026_12_01_090000__add_x"
	m3   = "2026_12_02_090000__add_y"
)

func baseline() Def {
	return Def{ID: base, Description: "baseline", Up: SQL("SELECT 1"), Down: Irreversible("baseline")}
}

func rev(id string) Def {
	return Def{ID: id, Description: "reversible " + id, Up: SQL("SELECT 1"), Down: SQL("SELECT 2"), DataLoss: "nothing"}
}

func spec() Spec { return Spec{Schema: "test_schema", Baseline: base} }

func TestNewSetSortsValidatesAndChecksums(t *testing.T) {
	s, err := NewSet(spec(), src(base, m2, m3), []Def{rev(m3), baseline(), rev(m2)})
	if err != nil {
		t.Fatal(err)
	}
	ms := s.Migrations()
	if len(ms) != 3 || ms[0].ID() != base || ms[1].ID() != m2 || ms[2].ID() != m3 {
		t.Fatalf("order %v", ids(ms))
	}
	if ms[0].Reversible() || ms[0].DataLoss() != "" || !ms[1].Reversible() || ms[1].DataLoss() != "nothing" {
		t.Fatal("reversibility or data loss wrong")
	}
	// CRLF is normalised before hashing: the checksum is the LF form's.
	want := sha256.Sum256([]byte("package migrations // " + m2 + "\n"))
	if got := s.checksumOf(m2); string(got) != string(want[:]) {
		t.Fatalf("checksum %x, want %x", got, want)
	}
	if s.Schema() != "test_schema" {
		t.Fatal(s.Schema())
	}
}

func TestNewSetRefusals(t *testing.T) {
	cases := []struct {
		name string
		fs   fstest.MapFS
		defs []Def
		want string
	}{
		{"bad id", src(base, "2026_12_01_090000__Bad"), []Def{baseline(), rev("2026_12_01_090000__Bad")}, "invalid migration id"},
		{"duplicate", src(base, m2), []Def{baseline(), rev(m2), rev(m2)}, "duplicate migration id"},
		{"missing file", src(base), []Def{baseline(), rev(m2)}, "no embedded source file"},
		{"orphan file", src(base, m2, m3), []Def{baseline(), rev(m2)}, "is not registered"},
		{"no baseline", src(m2), []Def{rev(m2)}, "first migration"},
		{"reversible baseline", src(base), []Def{rev(base)}, "baseline must be irreversible"},
		{"empty description", src(base, m2), []Def{baseline(), {ID: m2, Up: SQL("SELECT 1"), Down: SQL("SELECT 1"), DataLoss: "x"}}, "description"},
		{"multiline description", src(base, m2), []Def{baseline(), {ID: m2, Description: "a\nb", Up: SQL("SELECT 1"), Down: SQL("SELECT 1"), DataLoss: "x"}}, "description"},
		{"no up", src(base, m2), []Def{baseline(), {ID: m2, Description: "d", Down: SQL("SELECT 1"), DataLoss: "x"}}, "no Up"},
		{"no down", src(base, m2), []Def{baseline(), {ID: m2, Description: "d", Up: SQL("SELECT 1"), DataLoss: "x"}}, "no Down"},
		{"reversible without data loss", src(base, m2), []Def{baseline(), {ID: m2, Description: "d", Up: SQL("SELECT 1"), Down: SQL("SELECT 1")}}, "DataLoss"},
		{"irreversible with data loss", src(base, m2), []Def{baseline(), {ID: m2, Description: "d", Up: SQL("SELECT 1"), Down: Irreversible("r"), DataLoss: "x"}}, "DataLoss"},
		{"irreversible without reason", src(base, m2), []Def{baseline(), {ID: m2, Description: "d", Up: SQL("SELECT 1"), Down: Irreversible("")}}, "reason"},
		{"empty sql", src(base, m2), []Def{baseline(), {ID: m2, Description: "d", Up: SQL(), Down: SQL("SELECT 1"), DataLoss: "x"}}, "no Up"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := NewSet(spec(), c.fs, c.defs)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
	if _, err := NewSet(Spec{Schema: "Bad-Name", Baseline: base}, src(base), []Def{baseline()}); err == nil {
		t.Fatal("an invalid schema name was accepted")
	}
}

func TestIrreversibleDownReturnsErrIrreversible(t *testing.T) {
	s, err := NewSet(spec(), src(base), []Def{baseline()})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Migrations()[0].Down(t.Context(), nil)
	if !errors.Is(err, ErrIrreversible) || !strings.Contains(err.Error(), "baseline") {
		t.Fatalf("Down = %v", err)
	}
}

func TestRegistryResolvesOwnersAndRefusesDuplicates(t *testing.T) {
	a, err := NewSet(Spec{Schema: "schema_a", Baseline: base}, src(base, m2), []Def{baseline(), rev(m2)})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSet(Spec{Schema: "schema_b", Baseline: "2026_11_28_161112__rc2_baseline_b"},
		src("2026_11_28_161112__rc2_baseline_b", m3),
		[]Def{{ID: "2026_11_28_161112__rc2_baseline_b", Description: "b", Up: SQL("SELECT 1"), Down: Irreversible("baseline")}, rev(m3)})
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRegistry(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if s, m, ok := r.Lookup(m3); !ok || s != b || m.ID() != m3 {
		t.Fatalf("Lookup(m3) = %v %v %v", s, m, ok)
	}
	if _, _, ok := r.Lookup("2026_12_09_090000__nope"); ok {
		t.Fatal("unknown id resolved")
	}
	if s := r.Set("schema_a"); s != a {
		t.Fatal("Set by name")
	}

	// The same id in two schemas is refused (D14: unique across all schemas).
	c, err := NewSet(Spec{Schema: "schema_c", Baseline: "2026_11_28_161112__rc2_baseline_c"},
		src("2026_11_28_161112__rc2_baseline_c", m2),
		[]Def{{ID: "2026_11_28_161112__rc2_baseline_c", Description: "c", Up: SQL("SELECT 1"), Down: Irreversible("baseline")}, rev(m2)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRegistry(a, c); err == nil || !strings.Contains(err.Error(), m2) {
		t.Fatalf("duplicate across schemas: %v", err)
	}
	if _, err := NewRegistry(a, a); err == nil {
		t.Fatal("a schema registered twice was accepted")
	}
}

func ids(ms []Migration) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID()
	}
	return out
}

// A build-constrained migration file (the test-only synthetic migrations,
// build tag schemamig_synthetic) is embedded by every build but registered
// only by the builds that compile it: unregistered, it is ignored.
func TestBuildConstrainedFileIsIgnoredWhenUnregistered(t *testing.T) {
	fs := src(base)
	fs["2099_01_01_000000__synthetic_e2e_test.go"] = &fstest.MapFile{Data: []byte("//go:build schemamig_synthetic\n\npackage migrations\n")}
	s, err := NewSet(spec(), fs, []Def{baseline()})
	if err != nil || len(s.Migrations()) != 1 {
		t.Fatalf("%v %v", s, err)
	}
	// Registered (the tagged build), it is an ordinary migration.
	syn := rev("2099_01_01_000000__synthetic_e2e_test")
	s, err = NewSet(spec(), fs, []Def{baseline(), syn})
	if err != nil || len(s.Migrations()) != 2 {
		t.Fatalf("%v %v", s, err)
	}
	// An unconstrained orphan is still refused.
	fs["2099_01_02_000000__orphan.go"] = &fstest.MapFile{Data: []byte("package migrations\n")}
	if _, err := NewSet(spec(), fs, []Def{baseline()}); err == nil {
		t.Fatal("an unconstrained orphan was accepted")
	}
}

// checksumOf is the recorded checksum of a migration of s (nil if unknown).
func (s *Set) checksumOf(id string) []byte {
	if m, ok := s.byID[id]; ok {
		return m.checksum
	}
	return nil
}
