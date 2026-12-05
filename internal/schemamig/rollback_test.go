package schemamig

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func synthRegistry(t *testing.T, defs ...Def) (*Registry, *Set) {
	t.Helper()
	set := synthSet(t, defs, nil)
	r, err := NewRegistry(set)
	if err != nil {
		t.Fatal(err)
	}
	return r, set
}

// atVersion creates synth with defs applied (on a closed connection, so no
// other session stays connected).
func atVersion(t *testing.T, defs ...Def) string {
	t.Helper()
	dsn := testDB(t)
	o := opts(&lineLog{})
	o.Create = true
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, defs, nil)}, o); err != nil {
		t.Fatal(err)
	}
	return dsn
}

func ropts(l *lineLog) RollbackOptions { return RollbackOptions{Options: opts(l)} }

// snapshot reads history and relations on a short-lived connection.
func snapshot(t *testing.T, dsn string) string {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	var hasHistory bool
	if err := conn.QueryRow(context.Background(), `SELECT to_regclass('synth.schema_migrations') IS NOT NULL`).Scan(&hasHistory); err != nil {
		t.Fatal(err)
	}
	h := "no history"
	if hasHistory {
		h = strings.Join(history(t, conn), ",")
	}
	return h + " | " + relations(t, conn)
}

func TestRollbackForwardRollbackForward(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def(), synthM3Def()}
	dsn := atVersion(t, all...)
	reg, set := synthRegistry(t, all...)
	top := snapshot(t, dsn)

	l := &lineLog{}
	waitSessionsGone(t, dsn)
	out, err := Rollback(context.Background(), dsn, reg, synthM3, ropts(l))
	if err != nil || out != RolledBack {
		t.Fatalf("rollback m3: %v %v", out, err)
	}
	l.has(t, "schema rollback synth: "+synthM3+" (add items.note): drops items.note")
	l.has(t, "schema rollback synth: [ok] "+synthM3)
	mid := snapshot(t, dsn)
	if mid != synthBase+","+synthM2+" | items,schema_migrations,t2,version" {
		t.Fatalf("after one rollback: %s", mid)
	}
	var cols int
	conn := connect(t, dsn)
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.columns WHERE table_schema = 'synth' AND table_name = 'items' AND column_name = 'note'`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("note column %d %v", cols, err)
	}
	conn.Close(context.Background())

	// Forward again restores the same structure.
	if _, err := Migrate(context.Background(), dsn, []*Set{set}, opts(&lineLog{})); err != nil {
		t.Fatal(err)
	}
	if again := snapshot(t, dsn); again != top {
		t.Fatalf("forward again: %s, want %s", again, top)
	}
}

func TestRollbackRefusalsChangeNothing(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def(), synthM3Def()}
	dsn := atVersion(t, all...)
	reg, _ := synthRegistry(t, all...)
	before := snapshot(t, dsn)
	cases := []struct {
		id   string
		want error
		text string
	}{
		{"2026_12_05_120000__add_crawler_telemtry", ErrUnknownID, "unknown migration id 2026_12_05_120000__add_crawler_telemtry"},
		{synthM2, ErrNotLatest, synthM2 + " is not the latest applied migration of synth; roll back " + synthM3 + " first"},
		{synthBase, ErrNotLatest, "roll back " + synthM3 + " first"},
	}
	for _, c := range cases {
		l := &lineLog{}
		_, err := Rollback(context.Background(), dsn, reg, c.id, ropts(l))
		if !errors.Is(err, c.want) {
			t.Fatalf("%s: err %v", c.id, err)
		}
		l.has(t, c.text)
		if after := snapshot(t, dsn); after != before {
			t.Fatalf("%s changed %s -> %s", c.id, before, after)
		}
	}

	// The baseline alone: irreversible.
	dsn = atVersion(t, synthBaseline())
	reg, _ = synthRegistry(t, synthBaseline())
	l := &lineLog{}
	_, err := Rollback(context.Background(), dsn, reg, synthBase, ropts(l))
	if !errors.Is(err, ErrIrreversible) || !strings.Contains(err.Error(), "oldest supported structure") {
		t.Fatalf("baseline: %v", err)
	}
}

func TestRollbackRepeatedIsANoOp(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def()}
	dsn := atVersion(t, all...)
	reg, _ := synthRegistry(t, all...)
	waitSessionsGone(t, dsn)
	if _, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(&lineLog{})); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, dsn)
	l := &lineLog{}
	out, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(l))
	if err != nil || out != NotApplied {
		t.Fatalf("repeat: %v %v", out, err)
	}
	l.has(t, "schema rollback synth: "+synthM2+" is not applied; nothing to roll back")
	if after := snapshot(t, dsn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
}

func TestRollbackFailureKeepsHistoryAndRetrySucceeds(t *testing.T) {
	broken := Def{ID: synthM2, Description: "add t2", Up: SQL(`CREATE TABLE synth.t2 (id integer PRIMARY KEY)`),
		Down: SQL(`DROP TABLE synth.t2`, `SELECT 1/0`), DataLoss: "drops synth.t2"}
	dsn := atVersion(t, synthBaseline(), broken)
	reg, _ := synthRegistry(t, synthBaseline(), broken)
	before := snapshot(t, dsn)
	l := &lineLog{}
	waitSessionsGone(t, dsn)
	if _, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(l)); err == nil || !strings.Contains(err.Error(), "22012") {
		t.Fatalf("err %v", err)
	}
	l.has(t, "schema rollback synth: [failed] "+synthM2)
	if after := snapshot(t, dsn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	// A fixed Down (same checksum here: the synthetic sources are per id).
	reg, _ = synthRegistry(t, synthBaseline(), synthM2Def())
	waitSessionsGone(t, dsn)
	if out, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(&lineLog{})); err != nil || out != RolledBack {
		t.Fatalf("retry: %v %v", out, err)
	}
}

func TestRollbackInSequenceAndOutOfOrder(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def(), synthM3Def()}
	dsn := atVersion(t, all...)
	reg, _ := synthRegistry(t, all...)
	if _, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(&lineLog{})); !errors.Is(err, ErrNotLatest) {
		t.Fatalf("second before first: %v", err)
	}
	for _, id := range []string{synthM3, synthM2} {
		waitSessionsGone(t, dsn)
		if out, err := Rollback(context.Background(), dsn, reg, id, ropts(&lineLog{})); err != nil || out != RolledBack {
			t.Fatalf("%s: %v %v", id, out, err)
		}
	}
	if got := snapshot(t, dsn); got != synthBase+" | items,schema_migrations,version" {
		t.Fatalf("after two rollbacks: %s", got)
	}
}

func TestRollbackRefusesWhileOtherSessionsAreConnected(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def()}
	dsn := atVersion(t, all...)
	reg, _ := synthRegistry(t, all...)
	other := connect(t, dsn)
	before := snapshot(t, dsn)
	if _, err := Rollback(context.Background(), dsn, reg, synthM2, ropts(&lineLog{})); !errors.Is(err, ErrOtherSessions) ||
		!strings.Contains(err.Error(), "--allow-other-sessions") {
		t.Fatalf("err %v", err)
	}
	if after := snapshot(t, dsn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	o := ropts(&lineLog{})
	o.AllowOtherSessions = true
	if out, err := Rollback(context.Background(), dsn, reg, synthM2, o); err != nil || out != RolledBack {
		t.Fatalf("allowed: %v %v", out, err)
	}
	other.Close(context.Background())
}

func TestRollbackDryRunWritesNothing(t *testing.T) {
	all := []Def{synthBaseline(), synthM2Def()}
	dsn := atVersion(t, all...)
	reg, _ := synthRegistry(t, all...)
	before := snapshot(t, dsn)
	l := &lineLog{}
	o := ropts(l)
	o.DryRun = true
	out, err := Rollback(context.Background(), dsn, reg, synthM2, o)
	if err != nil || out != WouldRollBack {
		t.Fatalf("dry run: %v %v", out, err)
	}
	l.has(t, "drops synth.t2")
	if after := snapshot(t, dsn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	if _, err := Rollback(context.Background(), dsn, reg, synthBase, o); !errors.Is(err, ErrNotLatest) {
		t.Fatalf("dry run of the baseline: %v", err)
	}
}

func TestDropHistory(t *testing.T) {
	t.Run("refused with more than the baseline", func(t *testing.T) {
		all := []Def{synthBaseline(), synthM2Def()}
		dsn := atVersion(t, all...)
		_, set := synthRegistry(t, all...)
		before := snapshot(t, dsn)
		_, err := DropHistory(context.Background(), dsn, set, ropts(&lineLog{}))
		if !errors.Is(err, ErrRollbackRefused) || !strings.Contains(err.Error(), synthM2) {
			t.Fatalf("err %v", err)
		}
		if after := snapshot(t, dsn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	})
	t.Run("removes, then repeats as a no-op", func(t *testing.T) {
		dsn := testDB(t)
		makeRC2(t, dsn)
		_, set := synthRegistry(t, synthBaseline(), synthM2Def())
		if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, opts(&lineLog{})); err != nil {
			t.Fatal(err)
		}
		o := ropts(&lineLog{})
		o.AllowOtherSessions = true
		o.DryRun = true
		if out, err := DropHistory(context.Background(), dsn, set, o); err != nil || out != WouldRemoveHistory {
			t.Fatalf("dry run: %v %v", out, err)
		}
		o.DryRun = false
		l := &lineLog{}
		o.Log = l
		if out, err := DropHistory(context.Background(), dsn, set, o); err != nil || out != HistoryRemoved {
			t.Fatalf("drop: %v %v", out, err)
		}
		l.has(t, "schema rollback synth: [ok] the migration history was removed; the schema is the exact 0.8.0-rc2 structure again")
		if got := snapshot(t, dsn); got != "no history | items,version" {
			t.Fatalf("after: %s", got)
		}
		l = &lineLog{}
		o.Log = l
		if out, err := DropHistory(context.Background(), dsn, set, o); err != nil || out != NoHistory {
			t.Fatalf("repeat: %v %v", out, err)
		}
		l.has(t, "has no migration history")
		// The next start adopts it again.
		res, err := Migrate(context.Background(), dsn, []*Set{set}, opts(&lineLog{}))
		if err != nil || !res.Schemas[0].Adopted {
			t.Fatalf("re-adoption: %+v %v", res, err)
		}
	})
	t.Run("a tampered schema keeps its history", func(t *testing.T) {
		dsn := atVersion(t, synthBaseline())
		_, set := synthRegistry(t, synthBaseline())
		conn := connect(t, dsn)
		exec(t, conn, `CREATE TABLE synth.extra (x int)`)
		conn.Close(context.Background())
		before := snapshot(t, dsn)
		waitSessionsGone(t, dsn)
		if _, err := DropHistory(context.Background(), dsn, set, ropts(&lineLog{})); !errors.Is(err, ErrRC2Mismatch) {
			t.Fatalf("err %v", err)
		}
		if after := snapshot(t, dsn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	})
}
