package schemamig

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
)

func TestCreateAppliesBaselineAndEveryMigration(t *testing.T) {
	dsn := testDB(t)
	l := &lineLog{}
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)

	if _, err := Migrate(context.Background(), dsn, []*Set{set}, opts(l)); !errors.Is(err, ErrSchemaAbsent) {
		t.Fatalf("without Create an absent schema must be refused, got %v", err)
	}
	o := opts(l)
	o.Create = true
	res, err := Migrate(context.Background(), dsn, []*Set{set}, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Schemas) != 1 || !res.Schemas[0].Created || strings.Join(res.Schemas[0].Applied, ",") != synthBase+","+synthM2 {
		t.Fatalf("result %+v", res)
	}
	conn := connect(t, dsn)
	if got := strings.Join(history(t, conn), ","); got != synthBase+","+synthM2 {
		t.Fatalf("history %s", got)
	}
	if got := relations(t, conn); got != "items,schema_migrations,t2,version" {
		t.Fatalf("relations %s", got)
	}
	l.has(t, "schema migration synth: [ok] "+synthBase)
	l.has(t, "schema migration synth: [ok] "+synthM2)

	// The recorded checksum is the embedded file's, with app_version.
	var sum []byte
	var app string
	if err := conn.QueryRow(context.Background(), `SELECT checksum, app_version FROM synth.schema_migrations WHERE id = $1`, synthM2).Scan(&sum, &app); err != nil {
		t.Fatal(err)
	}
	if string(sum) != string(set.checksumOf(synthM2)) || app != "test" {
		t.Fatalf("checksum %x app %q", sum, app)
	}
}

func TestAdoptionRecordsTheBaselineAndChangesNothingElse(t *testing.T) {
	dsn := testDB(t)
	makeRC2(t, dsn)
	conn := connect(t, dsn)
	exec(t, conn, `INSERT INTO synth.items VALUES (1, 'kept'), (2, 'also kept')`)
	l := &lineLog{}
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)

	res, err := Migrate(context.Background(), dsn, []*Set{set}, opts(l))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Schemas[0].Adopted || strings.Join(res.Schemas[0].Applied, ",") != synthM2 {
		t.Fatalf("result %+v", res)
	}
	if got := strings.Join(history(t, conn), ","); got != synthBase+" adopted,"+synthM2 {
		t.Fatalf("history %s", got)
	}
	var n int
	if err := conn.QueryRow(context.Background(), `SELECT count(*) FROM synth.items`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("items %d %v", n, err)
	}
	l.has(t, "schema migration synth: adopting the existing 0.8.0-rc2 schema as "+synthBase+" (structure verified)")
	l.has(t, "schema migration synth: 1 pending (latest applied "+synthBase+")")
}

func TestAdoptionRefusesAMismatchedSchemaAndLeavesItUntouched(t *testing.T) {
	dsn := testDB(t)
	makeRC2(t, dsn)
	conn := connect(t, dsn)
	exec(t, conn, `CREATE TABLE synth.foreign_thing (x int)`)
	before := writeCounters(t, conn)
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)

	_, err := Migrate(context.Background(), dsn, []*Set{set}, opts(&lineLog{}))
	if err == nil || !strings.Contains(err.Error(), "foreign_thing") {
		t.Fatalf("err %v", err)
	}
	if got := relations(t, conn); got != "foreign_thing,items,version" {
		t.Fatalf("relations %s", got)
	}
	if after := writeCounters(t, conn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
}

func TestVerifyOnlyNeverWrites(t *testing.T) {
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)

	t.Run("adoption pending", func(t *testing.T) {
		dsn := testDB(t)
		makeRC2(t, dsn)
		conn := connect(t, dsn)
		before := writeCounters(t, conn)
		o := opts(&lineLog{})
		o.VerifyOnly = true
		_, err := Migrate(context.Background(), dsn, []*Set{set}, o)
		if !errors.Is(err, ErrAdoptionPending) || !strings.Contains(err.Error(), "migrate schema up --schema synth") {
			t.Fatalf("err %v", err)
		}
		if after := writeCounters(t, conn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	})
	t.Run("pending", func(t *testing.T) {
		dsn := testDB(t)
		o := opts(&lineLog{})
		o.Create = true
		if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, o); err != nil {
			t.Fatal(err)
		}
		conn := connect(t, dsn)
		before := writeCounters(t, conn)
		o.Create, o.VerifyOnly = false, true
		_, err := Migrate(context.Background(), dsn, []*Set{set}, o)
		if !errors.Is(err, ErrPending) || !strings.Contains(err.Error(), synthM2) {
			t.Fatalf("err %v", err)
		}
		if after := writeCounters(t, conn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	})
}

func TestRepeatedRunWritesNothing(t *testing.T) {
	dsn := testDB(t)
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)
	o := opts(&lineLog{})
	o.Create = true
	if _, err := Migrate(context.Background(), dsn, []*Set{set}, o); err != nil {
		t.Fatal(err)
	}
	conn := connect(t, dsn)
	before := writeCounters(t, conn)
	l := &lineLog{}
	res, err := Migrate(context.Background(), dsn, []*Set{set}, opts(l))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Schemas[0].Applied) != 0 || res.Schemas[0].Adopted || res.Schemas[0].Created {
		t.Fatalf("result %+v", res)
	}
	if after := writeCounters(t, conn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	l.has(t, "schema migration synth: up to date (2 migrations)")
}

func TestSkippedVersionsApplyInOrderInOneRun(t *testing.T) {
	dsn := testDB(t)
	o := opts(&lineLog{})
	o.Create = true
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, o); err != nil {
		t.Fatal(err)
	}
	l := &lineLog{}
	res, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def(), synthM3Def(), synthM4Def()}, nil)}, opts(l))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(res.Schemas[0].Applied, ","); got != synthM2+","+synthM3+","+synthM4 {
		t.Fatalf("applied %s", got)
	}
	l.has(t, "schema migration synth: 3 pending")
}

func TestHistoryRefusals(t *testing.T) {
	setup := func(t *testing.T, defs []Def) (string, *pgx.Conn) {
		dsn := testDB(t)
		o := opts(&lineLog{})
		o.Create = true
		if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, defs, nil)}, o); err != nil {
			t.Fatal(err)
		}
		return dsn, connect(t, dsn)
	}

	t.Run("unknown migration", func(t *testing.T) {
		dsn, conn := setup(t, []Def{synthBaseline(), synthM2Def()})
		before := writeCounters(t, conn)
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, opts(&lineLog{}))
		if !errors.Is(err, ErrUnknownMigration) || !strings.Contains(err.Error(), synthM2) || !strings.Contains(err.Error(), "newer release") {
			t.Fatalf("err %v", err)
		}
		if after := writeCounters(t, conn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	})
	t.Run("checksum mismatch", func(t *testing.T) {
		dsn, _ := setup(t, []Def{synthBaseline(), synthM2Def()})
		changed := fstest.MapFS{
			synthBase + ".go": {Data: []byte("package migrations\n// " + synthBase + "\n")},
			synthM2 + ".go":   {Data: []byte("package migrations\n// edited after publication\n")},
		}
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, changed)}, opts(&lineLog{}))
		if !errors.Is(err, ErrChecksumMismatch) || !strings.Contains(err.Error(), synthM2) {
			t.Fatalf("err %v", err)
		}
	})
	t.Run("out of order", func(t *testing.T) {
		dsn, conn := setup(t, []Def{synthBaseline(), synthM3Def()})
		before := writeCounters(t, conn)
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def(), synthM3Def()}, nil)}, opts(&lineLog{}))
		if !errors.Is(err, ErrInvalidHistory) || !strings.Contains(err.Error(), synthM2) {
			t.Fatalf("err %v", err)
		}
		if after := writeCounters(t, conn); after != before {
			t.Fatalf("%s -> %s", before, after)
		}
	})
	t.Run("generation marker", func(t *testing.T) {
		dsn, conn := setup(t, []Def{synthBaseline()})
		exec(t, conn, `UPDATE synth.version SET v = 2`)
		_, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)}, opts(&lineLog{}))
		if !errors.Is(err, ErrGeneration) {
			t.Fatalf("err %v", err)
		}
	})
}

func TestFailedMigrationIsRolledBackAndNotRecorded(t *testing.T) {
	dsn := testDB(t)
	o := opts(&lineLog{})
	o.Create = true
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, o); err != nil {
		t.Fatal(err)
	}
	broken := Def{ID: synthM3, Description: "broken", Up: SQL(`CREATE TABLE synth.half (x int)`, `SELECT no_such_function()`),
		Down: SQL(`DROP TABLE synth.half`), DataLoss: "drops synth.half"}
	l := &lineLog{}
	res, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def(), broken}, nil)}, opts(l))
	if err == nil || !strings.Contains(err.Error(), "42883") {
		t.Fatalf("err %v", err)
	}
	// The earlier migration of the run stays committed; the failed one left nothing.
	if got := strings.Join(res.Schemas[0].Applied, ","); got != synthM2 {
		t.Fatalf("applied %s", got)
	}
	conn := connect(t, dsn)
	if got := strings.Join(history(t, conn), ","); got != synthBase+","+synthM2 {
		t.Fatalf("history %s", got)
	}
	if got := relations(t, conn); strings.Contains(got, "half") {
		t.Fatalf("relations %s", got)
	}
	l.has(t, "schema migration synth: [failed] "+synthM3)
	l.has(t, "nothing was recorded")
	l.lacks(t, "[ok] "+synthM3)

	// With the list fixed, the next run applies it.
	fixed := Def{ID: synthM3, Description: "fixed", Up: SQL(`CREATE TABLE synth.half (x int)`), Down: SQL(`DROP TABLE synth.half`), DataLoss: "drops synth.half"}
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline(), synthM2Def(), fixed}, nil)}, opts(&lineLog{})); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(history(t, conn), ","); got != synthBase+","+synthM2+","+synthM3 {
		t.Fatalf("history %s", got)
	}
}

func TestStatusReportsWithoutWriting(t *testing.T) {
	dsn := testDB(t)
	conn := connect(t, dsn)
	set := synthSet(t, []Def{synthBaseline(), synthM2Def()}, nil)

	rep, err := Status(context.Background(), conn, set)
	if err != nil || rep.State != StateAbsent || !errors.Is(rep.Err(), ErrSchemaAbsent) {
		t.Fatalf("absent: %+v %v", rep, err)
	}
	makeRC2(t, dsn)
	if rep, err = Status(context.Background(), conn, set); err != nil || rep.State != StateAdoptionPending {
		t.Fatalf("adoption pending: %+v %v", rep, err)
	}
	if _, err := Migrate(context.Background(), dsn, []*Set{synthSet(t, []Def{synthBaseline()}, nil)}, opts(&lineLog{})); err != nil {
		t.Fatal(err)
	}
	before := writeCounters(t, conn)
	rep, err = Status(context.Background(), conn, set)
	if err != nil || rep.State != StatePending || len(rep.Pending) != 1 || rep.Pending[0].ID() != synthM2 ||
		len(rep.Applied) != 1 || !rep.Applied[0].Adopted {
		t.Fatalf("pending: %+v %v", rep, err)
	}
	if after := writeCounters(t, conn); after != before {
		t.Fatalf("%s -> %s", before, after)
	}
	if rep, err = Status(context.Background(), conn, synthSet(t, []Def{synthBaseline()}, nil)); err != nil || rep.State != StateCurrent || rep.Err() != nil {
		t.Fatalf("current: %+v %v", rep, err)
	}
}
