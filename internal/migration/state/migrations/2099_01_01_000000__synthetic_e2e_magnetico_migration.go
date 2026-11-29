//go:build schemamig_synthetic

package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// A synthetic later migration compiled only into test binaries (build tag
// schemamig_synthetic, never set by a release build): the end-to-end upgrade,
// container-order, legacy-coordination and rollback tests use it as "the next
// release". It is additive, as the authoring rule requires (plan §6, §11).
var _ = register(schemamig.Def{
	ID:          "2099_01_01_000000__synthetic_e2e_magnetico_migration",
	Description: "test only: synthetic later migration of magnetico_migration",
	Up: schemamig.SQL(
		`ALTER TABLE magnetico_migration.progress ADD COLUMN synthetic_e2e integer NOT NULL DEFAULT 0`,
	),
	Down: schemamig.SQL(
		`ALTER TABLE magnetico_migration.progress DROP COLUMN synthetic_e2e`,
	),
	DataLoss: "drops the test-only column magnetico_migration.progress.synthetic_e2e",
})
