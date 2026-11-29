package migrations

import (
	"os"
	"testing"

	"github.com/skobkin/magnetico-web/internal/pgtest"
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

// The frozen verifier is the exact RC2 structure, not only what RC2 itself
// checked (the version row and the crawler registry): the queue, quarantine,
// quota usage, triggers and trigger functions are compared too.
func TestFrozenVerifierIsStrict(t *testing.T) {
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	schemacatalog.CheckVerifierIsStrict(t, dsn, Set(), verifyRC2, map[string]string{
		"crawler column":           `ALTER TABLE magnetico_ingest.crawlers ADD COLUMN extra integer`,
		"quota trigger disabled":   `ALTER TABLE magnetico_ingest.queue DISABLE TRIGGER queue_usage_ins`,
		"quota trigger replica":    `ALTER TABLE magnetico_ingest.quarantine ENABLE REPLICA TRIGGER quarantine_usage_del`,
		"queue missing":            `DROP TABLE magnetico_ingest.queue CASCADE`,
		"quarantine missing":       `DROP TABLE magnetico_ingest.quarantine CASCADE`,
		"queue column nullable":    `ALTER TABLE magnetico_ingest.queue ALTER COLUMN info_hash DROP NOT NULL`,
		"queue extra column":       `ALTER TABLE magnetico_ingest.queue ADD COLUMN note text`,
		"queue unique missing":     `ALTER TABLE magnetico_ingest.queue DROP CONSTRAINT queue_info_hash_key`,
		"usage check missing":      `ALTER TABLE magnetico_ingest.usage DROP CONSTRAINT usage_used_bytes_check`,
		"quota trigger missing":    `DROP TRIGGER queue_usage_ins ON magnetico_ingest.queue`,
		"quarantine quota trigger": `DROP TRIGGER quarantine_usage_del ON magnetico_ingest.quarantine`,
		"truncate guard missing":   `DROP TRIGGER queue_no_truncate ON magnetico_ingest.queue`,
		"quota function changed": `CREATE OR REPLACE FUNCTION magnetico_ingest.usage_add() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RETURN NULL; END $$`,
		"extra trigger": `CREATE TRIGGER extra AFTER INSERT ON magnetico_ingest.usage FOR EACH ROW EXECUTE FUNCTION magnetico_ingest.reject_mutation()`,
	})
}
