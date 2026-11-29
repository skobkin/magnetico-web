//go:build schemamig_synthetic

package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// A synthetic later migration compiled only into test binaries (build tag
// schemamig_synthetic, never set by a release build): the end-to-end upgrade,
// container-order, legacy-coordination and rollback tests use it as "the next
// release". It is additive, as the authoring rule requires (plan §6, §11).
var _ = register(schemamig.Def{
	ID:          "2099_01_01_000000__synthetic_e2e_magnetico_ingest",
	Description: "test only: synthetic later migration of magnetico_ingest",
	Up: schemamig.SQL(
		`CREATE TABLE magnetico_ingest.synthetic_e2e (k integer PRIMARY KEY)`,
		`INSERT INTO magnetico_ingest.synthetic_e2e VALUES (1)`,
	),
	Down: schemamig.SQL(
		`DROP TABLE magnetico_ingest.synthetic_e2e`,
	),
	DataLoss: "drops the test-only table magnetico_ingest.synthetic_e2e",
})
