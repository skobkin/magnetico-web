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
const rc2DDLDigest = "386f5aac64babedfcec2c7c7bb12cb66909edf77838a331a0b5360fe1b7b8248"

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
		if _, err := tx.Exec(ctx, `ALTER TABLE magnetico_web.users ALTER COLUMN role SET DEFAULT 'admin'`); err != nil {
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
		"check dropped":                      `ALTER TABLE magnetico_web.api_tokens DROP CONSTRAINT api_tokens_label_length`,
		"foreign key":                        `ALTER TABLE magnetico_web.api_tokens DROP CONSTRAINT api_tokens_user_fkey`,
		"foreign-key check trigger disabled": `DO $$ DECLARE n text; BEGIN SELECT tgname INTO STRICT n FROM pg_trigger WHERE tgrelid = 'magnetico_web.api_tokens'::regclass AND tgisinternal AND tgname LIKE 'RI_ConstraintTrigger_c_%' LIMIT 1; EXECUTE format('ALTER TABLE magnetico_web.api_tokens DISABLE TRIGGER %I', n); END $$`,
		"index changed":                      `DROP INDEX magnetico_web.api_tokens_user_id_idx; CREATE INDEX api_tokens_user_id_idx ON magnetico_web.api_tokens (user_id DESC)`,
		"default dropped":                    `ALTER TABLE magnetico_web.api_tokens ALTER COLUMN created_at DROP DEFAULT`,
		"extra column":                       `ALTER TABLE magnetico_web.api_tokens ADD COLUMN note text`,
		"function added":                     `CREATE FUNCTION magnetico_web.f() RETURNS int LANGUAGE sql AS 'SELECT 1'`,
		"sequence added":                     `CREATE SEQUENCE magnetico_web.s`,
	})
}
