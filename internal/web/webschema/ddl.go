// Package webschema owns the magnetico_web PostgreSQL schema (docs/specs/
// web-v1.md §5): its migrations, the explicit non-destructive and idempotent
// initialization, the approved historical tracker seed, and the structural and
// privilege verification shared by the web service and the operator CLI.
//
// The schema is created only by `magnetico migrate web-schema-init`, from the
// versioned migrations in ./migrations (the first is the frozen 0.8.0-rc2
// baseline). The web service applies pending migrations of an existing schema
// at startup (automatic schema migration, on by default) and never creates an
// absent one.
//
// Table names deliberately avoid torrents/files/torrent_file_blobs/
// schema_version: persistence treats such tables in ANY schema as markers of
// the torrent schema family, which is why the version table is web_version.
package webschema

import "github.com/skobkin/magnetico-web/internal/advisory"

// Version is the only supported magnetico_web.web_version row.
const Version = 1

// trackersAdvisoryKey (transaction-scoped) serialises every tracker write; it
// comes from internal/advisory, the one registry of every key in the project.
const trackersAdvisoryKey = advisory.TrackersWrite
