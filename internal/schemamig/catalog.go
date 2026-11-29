package schemamig

// The normalised catalog of one schema, and the strict structural comparison
// with a frozen 0.8.0-rc2 catalog that every adoption and every history
// removal runs (plan §4, §12). It is never run on the normal startup of a
// schema with history: that is compared by its history only.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Catalog is a normalised catalog snapshot of one schema: relations, columns,
// types, defaults, constraints, indexes, triggers, functions, sequences,
// comments and (optionally) a digest of each table's rows. Every list is
// sorted. The frozen RC2 snapshots (testdata/rc2_catalog_<schema>.json of
// each migrations package) are written with it.
type Catalog struct {
	Schema      string   `json:"schema"`
	Relations   []string `json:"relations"`
	Columns     []string `json:"columns"`
	Constraints []string `json:"constraints"`
	Indexes     []string `json:"indexes"`
	Triggers    []string `json:"triggers"`
	Functions   []string `json:"functions"`
	Sequences   []string `json:"sequences"`
	Comments    []string `json:"comments"`
	Rows        []string `json:"rows"`
}

func ws(s string) string { return strings.Join(strings.Fields(s), " ") }

func collectSorted(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for i := range out {
		out[i] = ws(out[i])
	}
	sort.Strings(out)
	return out, nil
}

// catalogQueries are frozen with the snapshots: changing one changes how every
// snapshot is read.
var catalogQueries = []struct {
	field func(c *Catalog) *[]string
	sql   string
}{
	{func(c *Catalog) *[]string { return &c.Relations }, `SELECT c.relname || ' kind=' || c.relkind::text || ' persistence=' || c.relpersistence::text || ' rls=' || c.relrowsecurity
    || ' options=' || COALESCE(array_to_string(c.reloptions, ','), '')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND c.relkind IN ('r','p','v','m','f')`},
	{func(c *Catalog) *[]string { return &c.Columns }, `SELECT c.relname || '.' || lpad(a.attnum::text, 3, '0') || ' ' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
    || CASE WHEN a.attnotnull THEN ' not null' ELSE '' END
    || CASE WHEN a.attidentity::text <> '' THEN ' identity=' || a.attidentity::text ELSE '' END
    || CASE WHEN a.attgenerated::text <> '' THEN ' generated=' || a.attgenerated::text ELSE '' END
    || COALESCE(' default ' || pg_get_expr(d.adbin, d.adrelid), '')
    || CASE WHEN a.attcollation <> 0 AND a.attcollation <> (SELECT typcollation FROM pg_type WHERE oid = a.atttypid)
            THEN ' collate=' || a.attcollation::regcollation::text ELSE '' END
  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
  WHERE n.nspname = $1 AND c.relkind IN ('r','p','v','m','f') AND a.attnum > 0 AND NOT a.attisdropped`},
	{func(c *Catalog) *[]string { return &c.Constraints }, `SELECT c.relname || '.' || k.conname || ' ' || k.contype::text || ' deferrable=' || k.condeferrable
    || ' validated=' || k.convalidated || ' ' || pg_get_constraintdef(k.oid)
  FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND k.contype IN ('p','u','f','c','x','t')`},
	{func(c *Catalog) *[]string { return &c.Indexes }, `SELECT t.relname || '.' || i.relname || ' valid=' || x.indisvalid || ' ' || pg_get_indexdef(i.oid)
  FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class t ON t.oid = x.indrelid
  JOIN pg_namespace n ON n.oid = t.relnamespace WHERE n.nspname = $1`},
	{func(c *Catalog) *[]string { return &c.Triggers }, `SELECT c.relname || '.' || t.tgname || ' ' || pg_get_triggerdef(t.oid)
  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND NOT t.tgisinternal`},
	{func(c *Catalog) *[]string { return &c.Functions }, `SELECT p.proname || ' ' || pg_get_functiondef(p.oid)
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1`},
	{func(c *Catalog) *[]string { return &c.Sequences }, `SELECT c.relname || ' ' || format_type(s.seqtypid, NULL) || ' start=' || s.seqstart || ' inc=' || s.seqincrement
    || ' min=' || s.seqmin || ' max=' || s.seqmax || ' cycle=' || s.seqcycle
    || COALESCE(' owned_by=' || (SELECT oc.relname || '.' || a.attname FROM pg_depend d
         JOIN pg_class oc ON oc.oid = d.refobjid JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
         WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a','i') LIMIT 1), '')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_sequence s ON s.seqrelid = c.oid
  WHERE n.nspname = $1`},
	{func(c *Catalog) *[]string { return &c.Comments }, `SELECT c.relname || COALESCE('.' || a.attname, '') || ' ' || d.description
  FROM pg_description d JOIN pg_class c ON c.oid = d.objoid AND d.classoid = 'pg_class'::regclass
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid AND d.objsubid > 0
  WHERE n.nspname = $1`},
}

// CaptureCatalog reads the catalog of schema in tx, with search_path pinned
// to pg_catalog for the reads (every deparsed definition fully qualified) and
// restored afterwards. Relations in exclude are left out. withRows adds the
// row digests (every non-time column cast to text, rows sorted bytewise,
// whatever the database collation).
func CaptureCatalog(ctx context.Context, tx pgx.Tx, schema string, exclude map[string]bool, withRows bool) (*Catalog, error) {
	var path string
	if err := tx.QueryRow(ctx, `SELECT current_setting('search_path')`).Scan(&path); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('search_path', 'pg_catalog', true)`); err != nil {
		return nil, err
	}
	c, err := captureCatalog(ctx, tx, schema, exclude, withRows)
	if _, rerr := tx.Exec(ctx, `SELECT set_config('search_path', $1, true)`, path); rerr != nil && err == nil {
		err = rerr
	}
	return c, err
}

func captureCatalog(ctx context.Context, tx pgx.Tx, schema string, exclude map[string]bool, withRows bool) (*Catalog, error) {
	c := &Catalog{Schema: schema}
	skip := func(list []string) []string {
		var out []string
		for _, s := range list {
			name := strings.SplitN(s, " ", 2)[0]
			name = strings.SplitN(name, ".", 2)[0]
			if !exclude[name] {
				out = append(out, s)
			}
		}
		return out
	}
	for _, q := range catalogQueries {
		v, err := collectSorted(ctx, tx, q.sql, schema)
		if err != nil {
			return nil, fmt.Errorf("catalog %s: %w", schema, err)
		}
		*q.field(c) = skip(v)
	}
	if !withRows {
		return c, nil
	}
	tables, err := collectSorted(ctx, tx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND c.relkind = 'r'`, schema)
	if err != nil {
		return nil, err
	}
	for _, tbl := range tables {
		if exclude[tbl] {
			continue
		}
		cols, err := collectSorted(ctx, tx, `SELECT quote_ident(a.attname) FROM pg_attribute a
  WHERE a.attrelid = (quote_ident($1) || '.' || quote_ident($2))::regclass AND a.attnum > 0 AND NOT a.attisdropped
    AND a.atttypid NOT IN ('timestamptz'::regtype, 'timestamp'::regtype, 'date'::regtype)`, schema, tbl)
		if err != nil {
			return nil, err
		}
		expr := "''"
		if len(cols) > 0 {
			expr = concatWS(cols)
		}
		var n int64
		var digest string
		if err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(md5(string_agg(r, E'\n' ORDER BY r COLLATE "C")), '')
  FROM (SELECT `+expr+` AS r FROM `+quoteIdent(schema)+`.`+quoteIdent(tbl)+`) s`).Scan(&n, &digest); err != nil {
			return nil, err
		}
		c.Rows = append(c.Rows, fmt.Sprintf("%s rows=%d md5=%s", tbl, n, digest))
	}
	sort.Strings(c.Rows)
	return c, nil
}

// concatWS joins the column expressions with '|'. A function takes at most
// 100 arguments, the separator included, so a wider table is joined in
// nested groups (a table of up to 99 columns gets the plain form, unchanged).
func concatWS(cols []string) string {
	const maxArgs = 99
	if len(cols) <= maxArgs {
		return "concat_ws('|', " + strings.Join(cols, ", ") + ")"
	}
	var groups []string
	for len(cols) > 0 {
		n := min(len(cols), maxArgs)
		groups = append(groups, concatWS(cols[:n]))
		cols = cols[n:]
	}
	return concatWS(groups)
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// JSON renders the snapshot deterministically.
func (c *Catalog) JSON() []byte {
	b, _ := json.MarshalIndent(c, "", "  ")
	return append(b, '\n')
}

// ParseCatalog reads a snapshot written by JSON.
func ParseCatalog(b []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// DiffCatalogs lists the lines present in only one of the snapshots
// ("<section>: - want", "<section>: + got").
func DiffCatalogs(want, got *Catalog) []string {
	var out []string
	pairs := []struct {
		name string
		a, b []string
	}{
		{"relations", want.Relations, got.Relations}, {"columns", want.Columns, got.Columns},
		{"constraints", want.Constraints, got.Constraints}, {"indexes", want.Indexes, got.Indexes},
		{"triggers", want.Triggers, got.Triggers}, {"functions", want.Functions, got.Functions},
		{"sequences", want.Sequences, got.Sequences}, {"comments", want.Comments, got.Comments},
		{"rows", want.Rows, got.Rows},
	}
	for _, p := range pairs {
		as, bs := map[string]bool{}, map[string]bool{}
		for _, s := range p.a {
			as[s] = true
		}
		for _, s := range p.b {
			bs[s] = true
		}
		for _, s := range p.a {
			if !bs[s] {
				out = append(out, p.name+": - "+s)
			}
		}
		for _, s := range p.b {
			if !as[s] {
				out = append(out, p.name+": + "+s)
			}
		}
	}
	return out
}

// FrozenStructure is a schema's frozen 0.8.0-rc2 catalog, as its migrations
// package embeds it.
type FrozenStructure struct {
	// Catalog is the frozen snapshot (JSON written by Catalog.JSON).
	Catalog []byte
	// IgnoreColumnOrder compares columns without their position: RC2 accepted
	// structures whose columns were added by an in-place upgrade
	// (magnetico_migration v1 → v2).
	IgnoreColumnOrder bool
}

var (
	reOptions  = regexp.MustCompile(` options=.*$`)
	reColumnNo = regexp.MustCompile(`^([^ .]+)\.[0-9]{3} `)
	// The trigram operator classes are qualified by the schema pg_trgm was
	// installed in, which is the operator's choice.
	reTrgmOpclass = regexp.MustCompile(`\b[a-z_][a-z0-9_]*\.(gin_trgm_ops|gist_trgm_ops)\b`)
)

// structural normalises a snapshot for the structural comparison: no row
// digests (data), no comments and no storage options (an operator's tuning,
// which RC2 never checked), the trigram operator class unqualified, and
// optionally no column positions.
func (f FrozenStructure) structural(c *Catalog) *Catalog {
	norm := func(list []string, fn func(string) string) []string {
		out := make([]string, 0, len(list))
		for _, s := range list {
			out = append(out, reTrgmOpclass.ReplaceAllString(fn(s), "$1"))
		}
		sort.Strings(out)
		return out
	}
	same := func(s string) string { return s }
	cols := same
	if f.IgnoreColumnOrder {
		cols = func(s string) string { return reColumnNo.ReplaceAllString(s, "$1 ") }
	}
	return &Catalog{
		Schema:      c.Schema,
		Relations:   norm(c.Relations, func(s string) string { return reOptions.ReplaceAllString(s, "") }),
		Columns:     norm(c.Columns, cols),
		Constraints: norm(c.Constraints, same),
		Indexes:     norm(c.Indexes, same),
		Triggers:    norm(c.Triggers, same),
		Functions:   norm(c.Functions, same),
		Sequences:   norm(c.Sequences, same),
	}
}

// maxStructureDetails bounds the differences named in a refusal.
const maxStructureDetails = 12

// triggerEnablementSQL lists every trigger on a table of the schema that is
// not in the default enablement state 'O' (fires in origin and local
// replication mode): disabled ('D'), replica-only ('R') or always ('A').
// pg_get_triggerdef shows none of these, and it includes the internal
// triggers that enforce foreign keys, which the catalog snapshot leaves out.
// 0.8.0-rc2 created every trigger, internal ones included, in state 'O'.
const triggerEnablementSQL = `SELECT c.relname || '.' || t.tgname || ' enabled=' || t.tgenabled::text
    || CASE WHEN t.tgisinternal THEN ' (internal, ' || COALESCE(k.conname, 'no constraint') || ')' ELSE '' END
  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_constraint k ON k.oid = t.tgconstraint
  WHERE n.nspname = $1 AND t.tgenabled <> 'O'`

// VerifyStructure compares the structure of the frozen catalog's schema in tx
// with the frozen catalog: every relation, column, constraint, index,
// trigger, function and sequence, and nothing else. Every trigger, the
// internal foreign-key triggers included, must also be enabled as RC2 left it
// (state 'O'). In RC2IgnoreHistory mode schema_migrations is left out; in
// RC2Adopt mode it must not exist. It only reads, and names the differences
// (catalog names and definitions, never data).
func VerifyStructure(ctx context.Context, tx pgx.Tx, f FrozenStructure, mode RC2Mode) error {
	frozen, err := ParseCatalog(f.Catalog)
	if err != nil {
		return fmt.Errorf("the frozen catalog cannot be read: %w", err)
	}
	var exclude map[string]bool
	if mode == RC2IgnoreHistory {
		exclude = map[string]bool{"schema_migrations": true}
	}
	got, err := CaptureCatalog(ctx, tx, frozen.Schema, exclude, false)
	if err != nil {
		return err
	}
	diff := DiffCatalogs(f.structural(frozen), f.structural(got))
	enablement, err := collectSorted(ctx, tx, triggerEnablementSQL, frozen.Schema)
	if err != nil {
		return err
	}
	for _, t := range enablement {
		if !exclude[strings.SplitN(t, ".", 2)[0]] {
			diff = append(diff, "trigger enablement: - enabled=O, + "+t)
		}
	}
	if len(diff) == 0 {
		return nil
	}
	for i, d := range diff {
		if r := []rune(d); len(r) > 200 {
			diff[i] = string(r[:200]) + "…"
		}
	}
	n := len(diff)
	if n > maxStructureDetails {
		diff = append(diff[:maxStructureDetails], fmt.Sprintf("… %d more", n-maxStructureDetails))
	}
	return fmt.Errorf("the structure differs from the frozen 0.8.0-rc2 catalog (- expected, + found): %s", strings.Join(diff, "; "))
}
