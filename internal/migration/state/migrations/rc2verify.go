package migrations

// The frozen 0.8.0-rc2 verifier of the magnetico_migration schema (plan §4):
// a copy of the exact operational-schema v2 validation of
// internal/migration/state/schema_v2.go at e73dfb3f, with its literal
// declarations (PostgreSQL 17 renderings under the default search_path, as
// RC2 compared them).

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// verifyRC2 accepts exactly the operational schema v2 that RC2 accepted, with
// its version marker (component core, version 2). In RC2IgnoreHistory mode
// schema_migrations is left out of the inventory.
func verifyRC2(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error {
	inventory, details := readInventory(ctx, tx)
	if mode == schemamig.RC2IgnoreHistory {
		delete(inventory, "schema_migrations")
	}
	if len(details) > 0 {
		return errors.New(strings.Join(details, "; "))
	}
	if !sameNames(inventory, expectedSchemaV2) {
		var bad []string
		for _, name := range sortedNames(inventory) {
			if _, known := expectedSchemaV2[name]; !known {
				bad = append(bad, fmt.Sprintf("unexpected relation magnetico_migration.%s (%s)", name, relKindName(inventory[name])))
			}
		}
		for _, name := range sortedDefNames(expectedSchemaV2) {
			if inventory[name] == "" {
				bad = append(bad, "missing table magnetico_migration."+name)
			}
		}
		return errors.New("not the operational schema v2: " + strings.Join(bad, "; "))
	}
	if bad := validateOperationalSchema(ctx, tx, expectedSchemaV2); len(bad) > 0 {
		return errors.New("not the exact operational schema v2: " + strings.Join(bad, "; "))
	}
	rows, err := tx.Query(ctx, `SELECT component || '=' || version FROM magnetico_migration.operational_schema ORDER BY 1`)
	if err != nil {
		return err
	}
	markers, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if strings.Join(markers, ",") != "core=2" {
		return fmt.Errorf("operational_schema rows %v, want [core=2] (a legacy migration command of this release "+
			"inserts a missing marker)", markers)
	}
	return verifyStructure(ctx, tx, mode)
}

// expectedColumn mirrors one information_schema.columns row.
type expectedColumn struct {
	name     string
	dataType string // information_schema data_type rendering
	nullable bool
	defalt   string // normalized column_default; "" for none
	identity bool   // is_identity = 'YES' (GENERATED ALWAYS AS IDENTITY)
}

// expectedDef is one named constraint or index with its normalized
// definition.
type expectedDef struct {
	name string
	kind byte // constraints only: contype ('p','f','c','u')
	def  string
}

// expectedTable is the complete declared shape of one operational relation.
type expectedTable struct {
	columns     []expectedColumn // ordinal order
	constraints []expectedDef    // compared as a set
	indexes     []expectedDef    // non-constraint indexes, compared as a set
}

func col(name, dataType string, nullable bool, defalt string, identity bool) expectedColumn {
	return expectedColumn{name: name, dataType: dataType, nullable: nullable, defalt: defalt, identity: identity}
}

// normalizeDef collapses whitespace so hand-formatted DDL and catalog
// renderings compare equal.
func normalizeDef(s string) string { return strings.Join(strings.Fields(s), " ") }

var errorsConstraints = []expectedDef{
	{"errors_pkey", 'p', normalizeDef(`PRIMARY KEY (id)`)},
	{"errors_run_id_fkey", 'f', normalizeDef(
		`FOREIGN KEY (run_id) REFERENCES magnetico_migration.progress(run_id)`)},
	{"errors_scope_check", 'c', normalizeDef(
		`CHECK ((scope = ANY (ARRAY['record'::text, 'run'::text])))`)},
}

var errorsTable = expectedTable{
	columns: []expectedColumn{
		col("id", "bigint", false, "", true),
		col("run_id", "uuid", false, "", false),
		col("scope", "text", false, "", false),
		col("source_id", "bigint", true, "", false),
		col("source_info_hash", "bytea", true, "", false),
		col("stage", "text", false, "", false),
		col("category", "text", false, "", false),
		col("code", "text", false, "", false),
		col("details", "jsonb", true, "", false),
		col("attempts", "integer", false, "1", false),
		col("resolved", "boolean", false, "false", false),
		col("resolved_at", "timestamp with time zone", true, "", false),
		col("created_at", "timestamp with time zone", false, "now()", false),
	},
	constraints: errorsConstraints,
	indexes: []expectedDef{{
		"errors_run_record_unique", 0, normalizeDef(
			`CREATE UNIQUE INDEX errors_run_record_unique ON magnetico_migration.errors USING btree (run_id, source_id) WHERE (scope = 'record'::text)`),
	}},
}

var operationalSchemaTable = expectedTable{
	columns: []expectedColumn{
		col("component", "text", false, "", false),
		col("version", "integer", false, "", false),
		col("upgraded_at", "timestamp with time zone", false, "now()", false),
	},
	constraints: []expectedDef{
		{"operational_schema_pkey", 'p', normalizeDef(`PRIMARY KEY (component)`)},
	},
}

// progressColumns are the v2 progress columns: the 04A set plus data_revision.
var progressColumns = []expectedColumn{
	col("run_id", "uuid", false, "", false),
	col("phase", "text", false, "", false),
	col("source_fingerprint", "jsonb", false, "", false),
	col("source_adapter", "text", false, "", false),
	col("contract_version", "integer", false, "", false),
	col("codec_profile", "text", false, "", false),
	col("expected_total", "bigint", false, "", false),
	col("source_min_id", "bigint", false, "", false),
	col("source_max_id", "bigint", false, "", false),
	col("source_file_rows", "bigint", false, "", false),
	col("last_processed_id", "bigint", false, "", false),
	col("scanned_count", "bigint", false, "", false),
	col("success_count", "bigint", false, "", false),
	col("error_count", "bigint", false, "", false),
	col("run_error_count", "bigint", false, "0", false),
	col("blob_count", "bigint", false, "0", false),
	col("defer_indexes", "boolean", false, "", false),
	col("indexes_deferred", "boolean", false, "false", false),
	col("options", "jsonb", false, "", false),
	col("started_at", "timestamp with time zone", false, "now()", false),
	col("updated_at", "timestamp with time zone", false, "now()", false),
	col("data_revision", "bigint", false, "0", false),
}

var progressConstraints = []expectedDef{
	{"progress_pkey", 'p', normalizeDef(`PRIMARY KEY (run_id)`)},
}

var verificationRunsTable = expectedTable{
	columns: []expectedColumn{
		col("seq", "bigint", false, "", true),
		col("verification_id", "uuid", false, "", false),
		col("run_id", "uuid", false, "", false),
		col("kind", "text", false, "", false),
		col("state", "text", false, "", false),
		col("phase", "text", false, "", false),
		col("start_data_revision", "bigint", false, "", false),
		col("source_identity", "jsonb", true, "", false),
		col("source_fingerprint", "jsonb", true, "", false),
		col("source_checkpoint", "bigint", true, "", false),
		col("target_checkpoint", "bigint", true, "", false),
		col("expected_source_ids", "bigint", true, "", false),
		col("observed_source_ids", "bigint", true, "", false),
		col("expected_target_ids", "bigint", true, "", false),
		col("observed_target_ids", "bigint", true, "", false),
		col("verified_count", "bigint", false, "0", false),
		col("mismatch_count", "bigint", false, "0", false),
		col("unverifiable_count", "bigint", false, "0", false),
		col("assumed_single_count", "bigint", false, "0", false),
		col("issue_count", "bigint", false, "0", false),
		col("settings", "jsonb", false, "", false),
		col("started_at", "timestamp with time zone", false, "now()", false),
		col("updated_at", "timestamp with time zone", false, "now()", false),
		col("completed_at", "timestamp with time zone", true, "", false),
	},
	constraints: []expectedDef{
		{"verification_runs_pkey", 'p', normalizeDef(`PRIMARY KEY (verification_id)`)},
		{"verification_runs_run_id_fkey", 'f', normalizeDef(
			`FOREIGN KEY (run_id) REFERENCES magnetico_migration.progress(run_id)`)},
		{"verification_runs_kind_check", 'c', normalizeDef(
			`CHECK ((kind = ANY (ARRAY['decode'::text, 'content'::text])))`)},
		{"verification_runs_phase_check", 'c', normalizeDef(
			`CHECK ((phase = ANY (ARRAY['scanning'::text, 'extras'::text, 'complete'::text])))`)},
		{"verification_runs_seq_key", 'u', normalizeDef(`UNIQUE (seq)`)},
		{"verification_runs_state_check", 'c', normalizeDef(
			`CHECK ((state = ANY (ARRAY['running'::text, 'interrupted'::text, 'completed_pass'::text, 'completed_fail'::text, 'aborted'::text])))`)},
	},
	indexes: []expectedDef{{
		"verification_runs_recent", 0, normalizeDef(
			`CREATE INDEX verification_runs_recent ON magnetico_migration.verification_runs USING btree (kind, started_at DESC)`),
	}},
}

var verificationIssuesTable = expectedTable{
	columns: []expectedColumn{
		col("id", "bigint", false, "", true),
		col("verification_id", "uuid", false, "", false),
		col("source_id", "bigint", true, "", false),
		col("info_hash", "bytea", true, "", false),
		col("code", "text", false, "", false),
		col("stage", "text", false, "", false),
		col("severity", "text", false, "", false),
		col("details", "jsonb", true, "", false),
		col("created_at", "timestamp with time zone", false, "now()", false),
	},
	constraints: []expectedDef{
		{"verification_issues_pkey", 'p', normalizeDef(`PRIMARY KEY (id)`)},
		{"verification_issues_severity_check", 'c', normalizeDef(
			`CHECK ((severity = ANY (ARRAY['info'::text, 'mismatch'::text, 'coverage'::text, 'unverifiable'::text])))`)},
		{"verification_issues_verification_id_fkey", 'f', normalizeDef(
			`FOREIGN KEY (verification_id) REFERENCES magnetico_migration.verification_runs(verification_id)`)},
	},
	indexes: []expectedDef{
		{"verification_issues_by_run", 0, normalizeDef(
			`CREATE INDEX verification_issues_by_run ON magnetico_migration.verification_issues USING btree (verification_id)`)},
		{"verification_issues_run_code_unique", 0, normalizeDef(
			`CREATE UNIQUE INDEX verification_issues_run_code_unique ON magnetico_migration.verification_issues USING btree (verification_id, code) WHERE (source_id IS NULL)`)},
		{"verification_issues_unique", 0, normalizeDef(
			`CREATE UNIQUE INDEX verification_issues_unique ON magnetico_migration.verification_issues USING btree (verification_id, source_id, code) WHERE (source_id IS NOT NULL)`)},
	},
}

var retryRunsTable = expectedTable{
	columns: []expectedColumn{
		col("retry_id", "uuid", false, "", false),
		col("run_id", "uuid", false, "", false),
		col("state", "text", false, "", false),
		col("start_data_revision", "bigint", false, "", false),
		col("current_data_revision", "bigint", false, "", false),
		col("unresolved_at_start", "bigint", false, "", false),
		col("last_source_id", "bigint", true, "", false),
		col("attempted_count", "bigint", false, "0", false),
		col("fixed_count", "bigint", false, "0", false),
		col("still_invalid_count", "bigint", false, "0", false),
		col("missing_count", "bigint", false, "0", false),
		col("source_fingerprint", "jsonb", true, "", false),
		col("accepted_source_repair", "boolean", false, "false", false),
		col("previous_fingerprint", "jsonb", true, "", false),
		col("settings", "jsonb", false, "", false),
		col("started_at", "timestamp with time zone", false, "now()", false),
		col("updated_at", "timestamp with time zone", false, "now()", false),
		col("completed_at", "timestamp with time zone", true, "", false),
	},
	constraints: []expectedDef{
		{"retry_runs_pkey", 'p', normalizeDef(`PRIMARY KEY (retry_id)`)},
		{"retry_runs_run_id_fkey", 'f', normalizeDef(
			`FOREIGN KEY (run_id) REFERENCES magnetico_migration.progress(run_id)`)},
		{"retry_runs_state_check", 'c', normalizeDef(
			`CHECK ((state = ANY (ARRAY['running'::text, 'interrupted'::text, 'completed_clean'::text, 'completed_remaining'::text, 'aborted'::text])))`)},
	},
	indexes: []expectedDef{{
		"retry_runs_by_run", 0, normalizeDef(
			`CREATE INDEX retry_runs_by_run ON magnetico_migration.retry_runs USING btree (run_id)`),
	}},
}

var retryAttemptsTable = expectedTable{
	columns: []expectedColumn{
		col("id", "bigint", false, "", true),
		col("retry_id", "uuid", false, "", false),
		col("run_id", "uuid", false, "", false),
		col("source_id", "bigint", false, "", false),
		col("source_info_hash", "bytea", true, "", false),
		col("outcome", "text", false, "", false),
		col("stage", "text", false, "", false),
		col("code", "text", false, "", false),
		col("details", "jsonb", true, "", false),
		col("attempted_at", "timestamp with time zone", false, "now()", false),
	},
	constraints: []expectedDef{
		{"retry_attempts_outcome_check", 'c', normalizeDef(
			`CHECK ((outcome = ANY (ARRAY['fixed'::text, 'still_invalid'::text, 'missing_source'::text])))`)},
		{"retry_attempts_pkey", 'p', normalizeDef(`PRIMARY KEY (id)`)},
		{"retry_attempts_retry_id_fkey", 'f', normalizeDef(
			`FOREIGN KEY (retry_id) REFERENCES magnetico_migration.retry_runs(retry_id)`)},
	},
	indexes: []expectedDef{
		{"retry_attempts_by_run", 0, normalizeDef(
			`CREATE INDEX retry_attempts_by_run ON magnetico_migration.retry_attempts USING btree (run_id, attempted_at)`)},
		{"retry_attempts_unique", 0, normalizeDef(
			`CREATE UNIQUE INDEX retry_attempts_unique ON magnetico_migration.retry_attempts USING btree (retry_id, source_id)`)},
	},
}

// expectedSchemaV2 is the exact current operational schema (04B).
var expectedSchemaV2 = map[string]expectedTable{
	"progress":            {columns: progressColumns, constraints: progressConstraints},
	"errors":              errorsTable,
	"operational_schema":  operationalSchemaTable,
	"verification_runs":   verificationRunsTable,
	"verification_issues": verificationIssuesTable,
	"retry_runs":          retryRunsTable,
	"retry_attempts":      retryAttemptsTable,
}

// readInventory reads the schema's relations (name -> kind), refusing any
// non-table relation outright. Identity columns' owned sequences are
// excluded (they are structural, proven by the column identity flags);
// stray sequences count as foreign objects.
func readInventory(ctx context.Context, q querier) (map[string]string, []string) {
	rows, err := q.Query(ctx, `SELECT c.relname, c.relkind::text
        FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'magnetico_migration' AND c.relkind IN ('r','p','v','m','f','S')
          AND NOT (c.relkind = 'S' AND EXISTS (
              SELECT 1 FROM pg_depend d
              WHERE d.classid = 'pg_class'::regclass
                AND d.objid = c.oid AND d.deptype IN ('i','a')))
        ORDER BY 1`)
	if err != nil {
		return nil, []string{err.Error()}
	}
	inventory := map[string]string{}
	var details []string
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			rows.Close()
			return nil, []string{err.Error()}
		}
		if kind != "r" {
			details = append(details, fmt.Sprintf(
				"magnetico_migration.%s is a %s, not a table", name, relKindName(kind)))
			continue
		}
		inventory[name] = kind
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, []string{err.Error()}
	}
	sort.Strings(details)
	return inventory, details
}

func relKindName(kind string) string {
	switch kind {
	case "r":
		return "table"
	case "p":
		return "partitioned table"
	case "v":
		return "view"
	case "m":
		return "materialized view"
	case "f":
		return "foreign table"
	case "S":
		return "sequence"
	case "i", "I":
		return "index"
	default:
		return kind
	}
}

func sameNames(inventory map[string]string, expected map[string]expectedTable) bool {
	if len(inventory) != len(expected) {
		return false
	}
	for name := range expected {
		if inventory[name] == "" {
			return false
		}
	}
	return true
}

func sortedNames(m map[string]string) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// validateOperationalSchema compares every expected relation's full
// definitions against the catalog. Read-only: it never issues DDL, so a
// refusal leaves the database untouched. Returns sorted mismatch details.
func validateOperationalSchema(ctx context.Context, q querier, expected map[string]expectedTable) []string {
	var details []string
	for _, name := range sortedDefNames(expected) {
		want := expected[name]
		regclass := "magnetico_migration." + name

		rows, err := q.Query(ctx, `SELECT column_name, data_type, is_nullable,
                COALESCE(column_default, ''), is_identity
            FROM information_schema.columns
            WHERE table_schema = 'magnetico_migration' AND table_name = $1
            ORDER BY ordinal_position`, name)
		if err != nil {
			details = append(details, err.Error())
			continue
		}
		var haveCols []expectedColumn
		for rows.Next() {
			var c expectedColumn
			var nullable, identity string
			if err := rows.Scan(&c.name, &c.dataType, &nullable, &c.defalt, &identity); err != nil {
				rows.Close()
				details = append(details, err.Error())
				break
			}
			c.nullable = nullable == "YES"
			c.defalt = normalizeDef(c.defalt)
			c.identity = identity == "YES"
			haveCols = append(haveCols, c)
		}
		rows.Close()
		details = appendColumnDetails(details, name, want.columns, haveCols)

		rows, err = q.Query(ctx, `SELECT conname, contype::text, pg_get_constraintdef(oid)
            FROM pg_constraint WHERE conrelid = to_regclass($1) ORDER BY conname`, regclass)
		if err != nil {
			details = append(details, err.Error())
			continue
		}
		var haveCons []expectedDef
		for rows.Next() {
			var d expectedDef
			var kind string
			if err := rows.Scan(&d.name, &kind, &d.def); err != nil {
				rows.Close()
				details = append(details, err.Error())
				break
			}
			if kind != "" {
				d.kind = kind[0]
			}
			d.def = normalizeDef(d.def)
			haveCons = append(haveCons, d)
		}
		rows.Close()
		details = appendDefDetails(details, name, "constraint", want.constraints, haveCons)

		rows, err = q.Query(ctx, `SELECT i.relname, ''::text, pg_get_indexdef(i.oid)
            FROM pg_index ix
            JOIN pg_class i ON i.oid = ix.indexrelid
            WHERE ix.indrelid = to_regclass($1) AND NOT ix.indisprimary
              AND NOT EXISTS (SELECT 1 FROM pg_constraint con WHERE con.conindid = i.oid)
            ORDER BY i.relname`, regclass)
		if err != nil {
			details = append(details, err.Error())
			continue
		}
		var haveIdx []expectedDef
		for rows.Next() {
			var d expectedDef
			var unused string
			if err := rows.Scan(&d.name, &unused, &d.def); err != nil {
				rows.Close()
				details = append(details, err.Error())
				break
			}
			d.def = normalizeDef(d.def)
			haveIdx = append(haveIdx, d)
		}
		rows.Close()
		details = appendDefDetails(details, name, "index", want.indexes, haveIdx)
	}
	sort.Strings(details)
	return details
}

func sortedDefNames(m map[string]expectedTable) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func appendColumnDetails(details []string, table string, want, have []expectedColumn) []string {
	byName := make(map[string]expectedColumn, len(have))
	for _, c := range have {
		byName[c.name] = c
	}
	for i, w := range want {
		h, ok := byName[w.name]
		if !ok {
			details = append(details, fmt.Sprintf("%s.%s: missing column", table, w.name))
			continue
		}
		if i < len(have) && have[i].name != w.name {
			details = append(details, fmt.Sprintf("%s: column order differs at ordinal %d (want %s, have %s)",
				table, i+1, w.name, have[i].name))
		}
		if h.dataType != w.dataType {
			details = append(details, fmt.Sprintf("%s.%s: type %s != %s", table, w.name, h.dataType, w.dataType))
		}
		if h.nullable != w.nullable {
			details = append(details, fmt.Sprintf("%s.%s: nullability %v != %v", table, w.name, h.nullable, w.nullable))
		}
		if h.defalt != w.defalt {
			details = append(details, fmt.Sprintf("%s.%s: default %q != %q", table, w.name, h.defalt, w.defalt))
		}
		if h.identity != w.identity {
			details = append(details, fmt.Sprintf("%s.%s: identity %v != %v", table, w.name, h.identity, w.identity))
		}
	}
	for _, c := range have {
		found := false
		for _, w := range want {
			if w.name == c.name {
				found = true
				break
			}
		}
		if !found {
			details = append(details, fmt.Sprintf("%s.%s: unexpected column", table, c.name))
		}
	}
	return details
}

func appendDefDetails(details []string, table, kind string, want, have []expectedDef) []string {
	byName := make(map[string]expectedDef, len(have))
	for _, d := range have {
		byName[d.name] = d
	}
	for _, w := range want {
		h, ok := byName[w.name]
		if !ok {
			details = append(details, fmt.Sprintf("%s: missing %s %s", table, kind, w.name))
			continue
		}
		if w.kind != 0 && h.kind != w.kind {
			details = append(details, fmt.Sprintf("%s: %s %s has type %q, want %q", table, kind, w.name, h.kind, w.kind))
		}
		if h.def != w.def {
			details = append(details, fmt.Sprintf("%s: %s %s definition differs:\n  want: %s\n  have: %s",
				table, kind, w.name, w.def, h.def))
		}
	}
	for _, d := range have {
		found := false
		for _, w := range want {
			if w.name == d.name {
				found = true
				break
			}
		}
		if !found {
			details = append(details, fmt.Sprintf("%s: unexpected %s %s", table, kind, d.name))
		}
	}
	return details
}

// rc2Catalog is the frozen catalog snapshot of the 0.8.0-rc2 structure (the
// same file the baseline test compares the baseline with). Adoption and
// history removal compare the schema with it exactly (VerifyStructure), on
// top of the RC2 checks above.
//
//go:embed testdata/rc2_catalog_magnetico_migration.json
var rc2Catalog []byte

func verifyStructure(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error {
	return schemamig.VerifyStructure(ctx, tx, schemamig.FrozenStructure{Catalog: rc2Catalog}, mode)
}
