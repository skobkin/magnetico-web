package opstats

import "context"

// Role selects the privilege set a caller needs on magnetico_stats.
type Role int

const (
	// RoleIngest writes statistics: DML on every table.
	RoleIngest Role = iota
	// RoleWeb reads statistics: SELECT on every table.
	RoleWeb
)

func (r Role) privileges() []string {
	if r == RoleIngest {
		return []string{"SELECT", "INSERT", "UPDATE", "DELETE"}
	}
	return []string{"SELECT"}
}

// MissingPrivileges returns "schema.table: PRIV" for every privilege the role
// lacks on an existing magnetico_stats relation of the group (and
// "magnetico_stats: USAGE"). An absent schema yields an empty list: Verify
// reports that. The current database user is checked. The ingest statistics
// check GroupStatistics only, so a missing telemetry grant never disables
// them (crawler-telemetry-v1 §6.8).
func MissingPrivileges(ctx context.Context, db DB, role Role, group Group) ([]string, error) {
	var exists, usage bool
	if err := db.QueryRow(ctx, `SELECT to_regnamespace($1) IS NOT NULL,
COALESCE(has_schema_privilege(current_user, to_regnamespace($1)::oid, 'USAGE'), false)`, SchemaName).Scan(&exists, &usage); err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	if !usage {
		return []string{SchemaName + ": USAGE"}, nil
	}
	// The migration history and the version marker are read by every status
	// check: SELECT on both, whatever the group.
	names := append(GroupTableNames(group), "schema_migrations")
	if group == GroupTelemetry {
		names = append(names, "stats_version")
	}
	var rels, privs []string
	for _, name := range names {
		ps := role.privileges()
		if name == "schema_migrations" || group == GroupTelemetry && name == "stats_version" {
			ps = []string{"SELECT"}
		}
		for _, p := range ps {
			rels, privs = append(rels, SchemaName+"."+name), append(privs, p)
		}
	}
	// Every pair in one statement, in order: the readiness checks run under
	// short bounds (crawler telemetry: 1 s on web, 2 s on ingest) that one
	// round trip per relation and privilege would exceed on a remote
	// database. A relation that does not exist is skipped.
	var missing []string
	if err := db.QueryRow(ctx, `SELECT COALESCE(array_agg(r || ': ' || p ORDER BY i), '{}')
FROM unnest($1::text[], $2::text[]) WITH ORDINALITY AS x(r, p, i)
WHERE CASE WHEN to_regclass(r) IS NULL THEN false ELSE NOT has_table_privilege(current_user, r, p) END`, rels, privs).Scan(&missing); err != nil {
		return nil, err
	}
	if len(missing) == 0 {
		return nil, nil
	}
	return missing, nil
}
