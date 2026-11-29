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
const rc2DDLDigest = "6d8c78d3d41bf25d1978a8fd9b223b8d3f7fdb3dc807d1e0065fe5832bcb490b"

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
	base, _ := Set().Through(Baseline)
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
	// RC2 never inventoried this schema's relations: the history table is
	// accepted in adoption mode too, as RC2 would have accepted it.
	inTx(func(tx pgx.Tx) {
		if err := verifyRC2(ctx, tx, schemamig.RC2Adopt); err != nil {
			t.Errorf("adoption mode: %v", err)
		}
	})
	inTx(func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, `ALTER TABLE magnetico_ingest.crawlers ADD COLUMN extra integer`); err != nil {
			t.Fatal(err)
		}
		if err := verifyRC2(ctx, tx, schemamig.RC2IgnoreHistory); err == nil {
			t.Error("a changed schema was accepted")
		}
	})
}
