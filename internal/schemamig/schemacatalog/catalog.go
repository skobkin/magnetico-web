// Package schemacatalog captures a normalised catalog snapshot of one
// PostgreSQL schema: tables, columns, types, defaults, constraints, indexes,
// triggers, functions, sequences, comments and a digest of each table's rows
// (time-valued columns excluded). It is test support: the frozen RC2 catalog
// snapshots (testdata/rc2_catalog_<schema>.json) are captured with it once,
// and the baseline tests compare a schema created from the baseline alone
// with them.
package schemacatalog

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Catalog is the normalised snapshot. Every list is sorted.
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

// Exclude lists relations left out of the snapshot (schema_migrations, so
// that a migrated schema can be compared with an RC2 one).
type Exclude map[string]bool

func ws(s string) string { return strings.Join(strings.Fields(s), " ") }

func collect(ctx context.Context, tx pgx.Tx, sql string, args ...any) ([]string, error) {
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

// Capture reads the snapshot of schema in one read-only transaction with
// search_path = pg_catalog, so every deparsed definition is fully qualified.
func Capture(ctx context.Context, conn *pgx.Conn, schema string, exclude Exclude) (*Catalog, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SET LOCAL search_path = pg_catalog`); err != nil {
		return nil, err
	}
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
	queries := []struct {
		dst *[]string
		sql string
	}{
		{&c.Relations, `SELECT c.relname || ' kind=' || c.relkind::text || ' persistence=' || c.relpersistence::text || ' rls=' || c.relrowsecurity
    || ' options=' || COALESCE(array_to_string(c.reloptions, ','), '')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND c.relkind IN ('r','p','v','m','f')`},
		{&c.Columns, `SELECT c.relname || '.' || lpad(a.attnum::text, 3, '0') || ' ' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
    || CASE WHEN a.attnotnull THEN ' not null' ELSE '' END
    || CASE WHEN a.attidentity::text <> '' THEN ' identity=' || a.attidentity::text ELSE '' END
    || CASE WHEN a.attgenerated::text <> '' THEN ' generated=' || a.attgenerated::text ELSE '' END
    || COALESCE(' default ' || pg_get_expr(d.adbin, d.adrelid), '')
    || CASE WHEN a.attcollation <> 0 AND a.attcollation <> (SELECT typcollation FROM pg_type WHERE oid = a.atttypid)
            THEN ' collate=' || a.attcollation::regcollation::text ELSE '' END
  FROM pg_attribute a JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
  WHERE n.nspname = $1 AND c.relkind IN ('r','p','v','m','f') AND a.attnum > 0 AND NOT a.attisdropped`},
		{&c.Constraints, `SELECT c.relname || '.' || k.conname || ' ' || k.contype::text || ' deferrable=' || k.condeferrable
    || ' validated=' || k.convalidated || ' ' || pg_get_constraintdef(k.oid)
  FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND k.contype IN ('p','u','f','c','x','t')`},
		{&c.Indexes, `SELECT t.relname || '.' || i.relname || ' valid=' || x.indisvalid || ' ' || pg_get_indexdef(i.oid)
  FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class t ON t.oid = x.indrelid
  JOIN pg_namespace n ON n.oid = t.relnamespace WHERE n.nspname = $1`},
		{&c.Triggers, `SELECT c.relname || '.' || t.tgname || ' ' || pg_get_triggerdef(t.oid)
  FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND NOT t.tgisinternal`},
		{&c.Functions, `SELECT p.proname || ' ' || pg_get_functiondef(p.oid)
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = $1`},
		{&c.Sequences, `SELECT c.relname || ' ' || format_type(s.seqtypid, NULL) || ' start=' || s.seqstart || ' inc=' || s.seqincrement
    || ' min=' || s.seqmin || ' max=' || s.seqmax || ' cycle=' || s.seqcycle
    || COALESCE(' owned_by=' || (SELECT oc.relname || '.' || a.attname FROM pg_depend d
         JOIN pg_class oc ON oc.oid = d.refobjid JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
         WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype IN ('a','i') LIMIT 1), '')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_sequence s ON s.seqrelid = c.oid
  WHERE n.nspname = $1`},
		{&c.Comments, `SELECT c.relname || COALESCE('.' || a.attname, '') || ' ' || d.description
  FROM pg_description d JOIN pg_class c ON c.oid = d.objoid AND d.classoid = 'pg_class'::regclass
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid AND d.objsubid > 0
  WHERE n.nspname = $1`},
	}
	for _, q := range queries {
		v, err := collect(ctx, tx, q.sql, schema)
		if err != nil {
			return nil, fmt.Errorf("catalog %s: %w", schema, err)
		}
		*q.dst = skip(v)
	}
	// Row digests: every non-time column cast to text, rows sorted.
	tables, err := collect(ctx, tx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  WHERE n.nspname = $1 AND c.relkind = 'r'`, schema)
	if err != nil {
		return nil, err
	}
	for _, tbl := range tables {
		if exclude[tbl] {
			continue
		}
		cols, err := collect(ctx, tx, `SELECT quote_ident(a.attname) FROM pg_attribute a
  WHERE a.attrelid = (quote_ident($1) || '.' || quote_ident($2))::regclass AND a.attnum > 0 AND NOT a.attisdropped
    AND a.atttypid NOT IN ('timestamptz'::regtype, 'timestamp'::regtype, 'date'::regtype)`, schema, tbl)
		if err != nil {
			return nil, err
		}
		expr := "''"
		if len(cols) > 0 {
			expr = "concat_ws('|', " + strings.Join(cols, ", ") + ")"
		}
		var n int64
		var digest string
		if err := tx.QueryRow(ctx, `SELECT count(*), COALESCE(md5(string_agg(r, E'\n' ORDER BY r)), '')
  FROM (SELECT `+expr+` AS r FROM `+quote(schema)+`.`+quote(tbl)+`) s`).Scan(&n, &digest); err != nil {
			return nil, err
		}
		c.Rows = append(c.Rows, fmt.Sprintf("%s rows=%d md5=%s", tbl, n, digest))
	}
	sort.Strings(c.Rows)
	return c, nil
}

func quote(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// JSON renders the snapshot deterministically.
func (c *Catalog) JSON() []byte {
	b, _ := json.MarshalIndent(c, "", "  ")
	return append(b, '\n')
}

// Parse reads a snapshot written by JSON.
func Parse(b []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

// Diff lists the lines present in only one of the snapshots ("- want", "+ got").
func Diff(want, got *Catalog) []string {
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
