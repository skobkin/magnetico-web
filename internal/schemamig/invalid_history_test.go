package schemamig

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// An existing history that is not a prefix of this binary's list (empty, the
// baseline missing, a gap) is invalid: every command refuses it and writes
// nothing, and the baseline never runs against the existing schema.
func TestInvalidHistoryIsRefusedByEveryCommand(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def(), synthM3Def()}
	cases := []struct {
		name    string
		applied []Def    // created with these
		tamper  []string // then this SQL
		detail  string
	}{
		{"empty history", all, []string{`DELETE FROM synth.schema_migrations`}, "the history is empty"},
		{"missing baseline", all, []string{`DELETE FROM synth.schema_migrations WHERE id = '` + synthBase + `'`},
			"the baseline " + synthBase + " is not recorded"},
		{"gap", []Def{synthBaseline(), synthM3Def()}, nil,
			"not a prefix of this binary's migrations: " + synthM2 + " is missing before " + synthM3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dsn := atVersion(t, c.applied...)
			conn := connect(t, dsn)
			exec(t, conn, c.tamper...)
			conn.Close(context.Background())
			reg, set := synthRegistry(t, all...)
			before := snapshot(t, dsn)
			check := func(what string, err error) {
				t.Helper()
				if !errors.Is(err, ErrInvalidHistory) || !strings.Contains(err.Error(), c.detail) {
					t.Fatalf("%s: err %v, want %v with %q", what, err, ErrInvalidHistory, c.detail)
				}
				if after := snapshot(t, dsn); after != before {
					t.Fatalf("%s changed %s -> %s", what, before, after)
				}
			}

			sc := connect(t, dsn)
			rep, err := Status(context.Background(), sc, set)
			if err != nil {
				t.Fatal(err)
			}
			sc.Close(context.Background())
			if rep.State != StateRefused {
				t.Fatalf("state %s", rep.State)
			}
			check("status", rep.Err())

			_, err = Migrate(context.Background(), dsn, []*Set{set}, opts(&lineLog{}))
			check("migrate", err)
			o := opts(&lineLog{})
			o.Create = true
			_, err = Migrate(context.Background(), dsn, []*Set{set}, o)
			check("migrate with create", err)

			ro := ropts(&lineLog{})
			for _, id := range []string{synthM3, synthM2} {
				_, err = Rollback(context.Background(), dsn, reg, id, ro)
				check("rollback "+id, err)
				ro.DryRun = true
				_, err = Rollback(context.Background(), dsn, reg, id, ro)
				check("rollback dry run "+id, err)
				ro.DryRun = false
			}
			_, err = DropHistory(context.Background(), dsn, set, ro)
			check("drop history", err)
			ro.DryRun = true
			_, err = DropHistory(context.Background(), dsn, set, ro)
			check("drop history dry run", err)
		})
	}
}

// A schema refused for its generation marker cannot have its history removed
// either (history removal never bypasses a refused state).
func TestDropHistoryRefusesAWrongGenerationMarker(t *testing.T) {
	dsn := atVersion(t, synthBaseline())
	_, set := synthRegistry(t, synthBaseline())
	conn := connect(t, dsn)
	exec(t, conn, `UPDATE synth.version SET v = 2`)
	conn.Close(context.Background())
	before := snapshot(t, dsn)
	for _, dry := range []bool{true, false} {
		o := ropts(&lineLog{})
		o.DryRun = dry
		if _, err := DropHistory(context.Background(), dsn, set, o); !errors.Is(err, ErrGeneration) {
			t.Fatalf("dry run %v: err %v", dry, err)
		}
		if after := snapshot(t, dsn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	}
}

// The runner never executes a baseline against an existing schema, even if a
// status were to list it as pending.
func TestApplyRefusesTheBaseline(t *testing.T) {
	dsn := atVersion(t, synthBaseline())
	set := synthSet(t, []Def{synthBaseline()}, nil)
	lc, err := openLockConn(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lc.release() }()
	r := &runner{lc: lc, o: opts(&lineLog{})}
	r.o.defaults()
	err = r.apply(context.Background(), set, set.list[0], "schema migration synth")
	if !errors.Is(err, ErrInvalidHistory) {
		t.Fatalf("err %v", err)
	}
	if got := snapshot(t, dsn); got != synthBase+" | items,schema_migrations,version" {
		t.Fatalf("after: %s", got)
	}
}
