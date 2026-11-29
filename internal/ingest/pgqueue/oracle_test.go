package pgqueue

// The magnetico_ingest verification that 0.8.0-rc2 ran at every start. It is
// no longer a runtime check (the migration history is): it stays here as the
// test oracle that the migrations produce the structure the code expects
// (plan §4). The adoption check is the frozen copy in migrations/rc2verify.go.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

type rowQueryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// verifyVersion checks ingest_version == {SchemaVersion}. A missing table
// (partial schema) is reported as ErrSchemaMissing.
func verifyVersion(ctx context.Context, q rowQueryer) error {
	var reg *string
	rows, err := q.Query(ctx, `SELECT to_regclass('magnetico_ingest.ingest_version')::text`)
	if err != nil {
		return err
	}
	if rows.Next() {
		if err := rows.Scan(&reg); err != nil {
			rows.Close()
			return err
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	if reg == nil {
		return ErrSchemaMissing
	}
	vrows, err := q.Query(ctx, `SELECT version FROM magnetico_ingest.ingest_version`)
	if err != nil {
		return err
	}
	defer vrows.Close()
	var versions []int32
	for vrows.Next() {
		var v int32
		if err := vrows.Scan(&v); err != nil {
			return err
		}
		versions = append(versions, v)
	}
	if err := vrows.Err(); err != nil {
		return err
	}
	if len(versions) != 1 || versions[0] != SchemaVersion {
		return fmt.Errorf("%w (found versions %v)", ErrSchemaMissing, versions)
	}
	return nil
}

// verifySchema is the verification run by InitSchema (existing schema) and by
// Open: the version row, then the structure of the crawler registry.
func verifySchema(ctx context.Context, q rowQueryer) error {
	if err := verifyVersion(ctx, q); err != nil {
		return err
	}
	return verifyCrawlers(ctx, q)
}

// crawlerColumns is the exact column list of magnetico_ingest.crawlers.
var crawlerColumns = map[string]string{
	"crawler_id": "uuid", "name": "text", "token_hash": "bytea", "enabled": "boolean",
	"created_at": "timestamp with time zone", "token_rotated_at": "timestamp with time zone",
	"disabled_at": "timestamp with time zone",
}

// verifyCrawlers checks that the registry has exactly the expected columns,
// the unique digest and case-insensitive name indexes, the digest length
// check and no triggers. It only reads.
func verifyCrawlers(ctx context.Context, q rowQueryer) error {
	var details []string
	collect := func(sql string, fn func(rows pgx.Rows) error) error {
		rows, err := q.Query(ctx, sql)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := fn(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}

	var reg *string
	if err := collect(`SELECT to_regclass('magnetico_ingest.crawlers')::text`, func(r pgx.Rows) error { return r.Scan(&reg) }); err != nil {
		return err
	}
	if reg == nil {
		return &SchemaInvalidError{Details: []string{"missing table crawlers"}}
	}

	have := map[string]string{}
	if err := collect(`SELECT a.attname, format_type(a.atttypid, a.atttypmod)
FROM pg_attribute a WHERE a.attrelid = 'magnetico_ingest.crawlers'::regclass AND a.attnum > 0 AND NOT a.attisdropped`,
		func(r pgx.Rows) error {
			var n, t string
			if err := r.Scan(&n, &t); err != nil {
				return err
			}
			have[n] = t
			return nil
		}); err != nil {
		return err
	}
	for n, t := range crawlerColumns {
		if have[n] != t {
			if have[n] == "" {
				details = append(details, "crawlers lacks column "+n)
			} else {
				details = append(details, fmt.Sprintf("crawlers.%s has type %s, want %s", n, have[n], t))
			}
		}
	}
	for n := range have {
		if _, ok := crawlerColumns[n]; !ok {
			details = append(details, "crawlers has unexpected column "+n)
		}
	}

	var uniqueDigest, uniqueName bool
	if err := collect(`SELECT pg_get_indexdef(i.indexrelid) FROM pg_index i
WHERE i.indrelid = 'magnetico_ingest.crawlers'::regclass AND i.indisunique`, func(r pgx.Rows) error {
		var def string
		if err := r.Scan(&def); err != nil {
			return err
		}
		switch {
		case strings.Contains(def, "(token_hash)"):
			uniqueDigest = true
		case strings.Contains(def, "lower(name)"):
			uniqueName = true
		}
		return nil
	}); err != nil {
		return err
	}
	if !uniqueDigest {
		details = append(details, "crawlers lacks a unique index on token_hash")
	}
	if !uniqueName {
		details = append(details, "crawlers lacks a unique index on lower(name)")
	}

	var hashLenCheck bool
	if err := collect(`SELECT EXISTS (SELECT 1 FROM pg_constraint
WHERE conrelid = 'magnetico_ingest.crawlers'::regclass AND contype = 'c'
  AND pg_get_constraintdef(oid) LIKE '%octet_length(token_hash) = 32%')`, func(r pgx.Rows) error { return r.Scan(&hashLenCheck) }); err != nil {
		return err
	}
	if !hashLenCheck {
		details = append(details, "crawlers lacks the token_hash length check")
	}

	var triggers int
	if err := collect(`SELECT count(*) FROM pg_trigger
WHERE tgrelid = 'magnetico_ingest.crawlers'::regclass AND NOT tgisinternal`, func(r pgx.Rows) error { return r.Scan(&triggers) }); err != nil {
		return err
	}
	if triggers > 0 {
		details = append(details, "crawlers has a trigger (none is allowed)")
	}

	if len(details) > 0 {
		sort.Strings(details)
		return &SchemaInvalidError{Details: details}
	}
	return nil
}
