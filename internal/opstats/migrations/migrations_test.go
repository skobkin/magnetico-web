package migrations

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
)

func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

// rc2DDLDigest pins the DDL text the baseline was rendered from (plan §4),
// computed by the rc2gen generator at 0.8.0-rc2 (e73dfb3f).
const rc2DDLDigest = "004934baee132545e23181eccce412f72d3a332777f5f517aec090e91c9992d4"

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
		if _, err := tx.Exec(ctx, `ALTER TABLE magnetico_stats.agg_hour DROP COLUMN covered_mask`); err != nil {
			t.Fatal(err)
		}
		if err := verifyRC2(ctx, tx, schemamig.RC2IgnoreHistory); err == nil {
			t.Error("a changed schema was accepted")
		}
	})
}

// The frozen verifier also compares the exact frozen RC2 structure: objects
// the RC2 verification never looked at are refused too (adoption and history
// removal only; a schema with history is compared by its history).
func TestFrozenVerifierIsStrict(t *testing.T) {
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	schemacatalog.CheckVerifierIsStrict(t, dsn, Set(), verifyRC2, map[string]string{
		"check dropped":   `ALTER TABLE magnetico_stats.agg_day DROP CONSTRAINT agg_day_counters_nonneg`,
		"default dropped": `ALTER TABLE magnetico_stats.agg_day ALTER COLUMN submit_requests DROP DEFAULT`,
		"index added":     `CREATE INDEX extra ON magnetico_stats.agg_day (submit_requests)`,
		"extra column":    `ALTER TABLE magnetico_stats.agg_day ADD COLUMN note bigint`,
		"function added":  `CREATE FUNCTION magnetico_stats.f() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		"trigger added": `CREATE FUNCTION magnetico_stats.f() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NEW; END $$;
CREATE TRIGGER t BEFORE INSERT ON magnetico_stats.agg_day FOR EACH ROW EXECUTE FUNCTION magnetico_stats.f()`,
		"sequence added": `CREATE SEQUENCE magnetico_stats.s`,
	})
}
