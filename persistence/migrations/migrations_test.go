package migrations

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
)

func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

// rc2DDLDigest pins the DDL text the baseline was rendered from (plan §4),
// computed by the rc2gen generator at 0.8.0-rc2 (e73dfb3f).
const rc2DDLDigest = "4c6553cdcb5ca40dde54b9c320dbecc6d08c7156a3b2561a2f17f70803d2d0e5"

func TestSetIsValidAndPinned(t *testing.T) {
	s := Set()
	if s.Schema() != Schema || s.Migrations()[0].ID() != Baseline || s.Migrations()[0].Reversible() {
		t.Fatalf("schema %s, first %s", s.Schema(), s.Migrations()[0].ID())
	}
	schemacatalog.CheckChecksums(t, s, ".")
}

func TestBaselineDDLDigestIsPinned(t *testing.T) {
	if got := schemacatalog.Digest(schemacatalog.BaselineStatements(t, Baseline+".go")); got != rc2DDLDigest {
		t.Fatalf("baseline DDL digest %s, pinned %s: the frozen baseline was changed", got, rc2DDLDigest)
	}
}

func TestBaselineEqualsTheRC2Catalog(t *testing.T) {
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	schemacatalog.CheckBaselineCatalog(t, dsn, Set(), "testdata/rc2_catalog_"+Schema+".json", nil)
}

func TestFrozenVerifierAcceptsTheBaselineAndRefusesChanges(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	base := schemacatalog.BaselineSet(t, Set(), ".")
	if _, err := schemamig.Migrate(ctx, dsn, []*schemamig.Set{base}, schemamig.Options{Create: true}); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	inTx := func(fn func(tx pgx.Tx)) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		fn(tx)
	}
	inTx(func(tx pgx.Tx) {
		if err := verifyRC2(ctx, tx, schemamig.RC2IgnoreHistory); err != nil {
			t.Errorf("the baseline is refused: %v", err)
		}
	})
	// In adoption mode the history table itself is an unexpected relation.
	inTx(func(tx pgx.Tx) {
		if err := verifyRC2(ctx, tx, schemamig.RC2Adopt); err == nil {
			t.Error("adoption mode accepted a schema with schema_migrations")
		}
	})
	inTx(func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `DROP INDEX magneticod.idx_torrents_total_size`); err != nil {
			t.Fatal(err)
		}
		if err := verifyRC2(ctx, tx, schemamig.RC2IgnoreHistory); err == nil {
			t.Error("a changed schema was accepted")
		}
	})
}

// A legacy magnetico layout anywhere in the database is refused before any
// classification, by every run and by the read-only status.
func TestLegacyLayoutIsNeverTouched(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, `CREATE TABLE public.files (id integer)`); err != nil {
		t.Fatal(err)
	}
	rep, err := schemamig.Status(ctx, conn, Set())
	if err != nil || rep.State != schemamig.StateRefused || !errors.Is(rep.Err(), schemamig.ErrGuard) {
		t.Fatalf("status %+v %v", rep, err)
	}
	if _, err := schemamig.Migrate(ctx, dsn, []*schemamig.Set{Set()}, schemamig.Options{Create: true}); !errors.Is(err, schemamig.ErrGuard) ||
		!strings.Contains(err.Error(), "public.files") {
		t.Fatalf("migrate: %v", err)
	}
	var schemas int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM pg_namespace WHERE nspname = 'magneticod'`).Scan(&schemas); err != nil || schemas != 0 {
		t.Fatalf("magneticod was created (%d, %v)", schemas, err)
	}
}

// A table named schema_version in another schema is unrelated (no legacy
// magnetico layout has one: it records its version in magneticod.migrations):
// the guard, initialisation, adoption and history removal all ignore it.
func TestUnrelatedSchemaVersionTableIsIgnored(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	exec := func(sql string) {
		t.Helper()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	status := func() *schemamig.Report {
		t.Helper()
		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		rep, err := schemamig.Status(ctx, conn, Set())
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		return rep
	}
	exec(`CREATE TABLE public.schema_version (version text NOT NULL)`)
	if rep := status(); rep.State != schemamig.StateAbsent {
		t.Fatalf("status of an empty database with public.schema_version: %v %v", rep.State, rep.Err())
	}
	if _, err := schemamig.Migrate(ctx, dsn, []*schemamig.Set{Set()}, schemamig.Options{Create: true}); err != nil {
		t.Fatalf("initialisation: %v", err)
	}
	// The session check is not under test, and the backends of the connections
	// closed above may not have exited yet.
	ro := schemamig.RollbackOptions{AllowOtherSessions: true}
	if out, err := schemamig.DropHistory(ctx, dsn, Set(), ro); err != nil || out != schemamig.HistoryRemoved {
		t.Fatalf("history removal: %v %v", out, err)
	}
	if rep := status(); rep.State != schemamig.StateAdoptionPending {
		t.Fatalf("status after the history removal: %v %v", rep.State, rep.Err())
	}
	if _, err := schemamig.Migrate(ctx, dsn, []*schemamig.Set{Set()}, schemamig.Options{}); err != nil {
		t.Fatalf("adoption: %v", err)
	}
	if rep := status(); rep.State != schemamig.StateCurrent {
		t.Fatalf("status after the adoption: %v %v", rep.State, rep.Err())
	}
	// A legacy layout next to it is still refused.
	exec(`CREATE TABLE public.files (id integer)`)
	if rep := status(); rep.State != schemamig.StateRefused || !errors.Is(rep.Err(), schemamig.ErrGuard) ||
		!strings.Contains(rep.Err().Error(), "public.files") {
		t.Fatalf("status with a legacy layout: %v %v", rep.State, rep.Err())
	}
}

// The frozen verifier also compares the exact frozen RC2 structure: objects
// the RC2 verification never looked at are refused too (adoption and history
// removal only; a schema with history is compared by its history).
func TestFrozenVerifierIsStrict(t *testing.T) {
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	schemacatalog.CheckVerifierIsStrict(t, dsn, Set(), verifyRC2, map[string]string{
		"check dropped":                       `ALTER TABLE magneticod.torrents DROP CONSTRAINT torrents_total_size_check`,
		"foreign key":                         `ALTER TABLE magneticod.torrent_file_blobs DROP CONSTRAINT torrent_file_blobs_torrent_id_fkey`,
		"foreign-key check trigger disabled":  `DO $$ DECLARE n text; BEGIN SELECT tgname INTO STRICT n FROM pg_trigger WHERE tgrelid = 'magneticod.torrent_file_blobs'::regclass AND tgisinternal AND tgname LIKE 'RI_ConstraintTrigger_c_%' LIMIT 1; EXECUTE format('ALTER TABLE magneticod.torrent_file_blobs DISABLE TRIGGER %I', n); END $$`,
		"foreign-key action trigger disabled": `DO $$ DECLARE n text; BEGIN SELECT tgname INTO STRICT n FROM pg_trigger WHERE tgrelid = 'magneticod.torrents'::regclass AND tgisinternal AND tgname LIKE 'RI_ConstraintTrigger_a_%' LIMIT 1; EXECUTE format('ALTER TABLE magneticod.torrents DISABLE TRIGGER %I', n); END $$`,
		"extra column":                        `ALTER TABLE magneticod.torrents ADD COLUMN note text`,
		"nullable column":                     `ALTER TABLE magneticod.torrents ALTER COLUMN name DROP NOT NULL`,
		"default added":                       `ALTER TABLE magneticod.torrents ALTER COLUMN discovered_on SET DEFAULT 1`,
		"identity changed":                    `ALTER TABLE magneticod.torrents ALTER COLUMN id SET GENERATED ALWAYS`,
		"index changed": `DROP INDEX magneticod.idx_torrents_total_size;
CREATE INDEX idx_torrents_total_size ON magneticod.torrents (total_size DESC)`,
		"function added": `CREATE FUNCTION magneticod.f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$`,
		"trigger added": `CREATE FUNCTION magneticod.f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER t BEFORE INSERT ON magneticod.torrents FOR EACH ROW EXECUTE FUNCTION magneticod.f()`,
	})
}
