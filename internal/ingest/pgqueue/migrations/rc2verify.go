package migrations

// The frozen 0.8.0-rc2 verifier of the magnetico_ingest schema (plan §4): a
// copy of pgqueue's RC2 verification (internal/ingest/pgqueue/schema.go at
// e73dfb3f) with literal expectations, which checked the version row and the
// crawler registry only, followed by the exact structural comparison with the
// frozen RC2 catalog (queue, quarantine, quota usage, triggers and their
// functions included). Every 0.8.0 release candidate created this schema with
// the same DDL, so nothing RC2 created is refused.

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

// rc2SchemaVersion is the only magnetico_ingest.ingest_version row RC2 accepted.
const rc2SchemaVersion = 1

var errMissing = errors.New("the magnetico_ingest schema is missing or has an unsupported version")

// verifyRC2 accepts what the 0.8.0-rc2 verification accepted and is the exact
// frozen RC2 structure. In RC2IgnoreHistory mode schema_migrations is left
// out; in RC2Adopt mode it must not exist.
func verifyRC2(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error {
	if err := verifySchema(ctx, tx); err != nil {
		return err
	}
	return verifyStructure(ctx, tx, mode)
}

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
		return errMissing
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
	if len(versions) != 1 || versions[0] != rc2SchemaVersion {
		return fmt.Errorf("%w (found versions %v)", errMissing, versions)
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
		return errors.New("missing table crawlers")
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
		return errors.New(strings.Join(details, "; "))
	}
	return nil
}

// rc2Catalog is the frozen catalog snapshot of the 0.8.0-rc2 structure (the
// same file the baseline test compares the baseline with). Adoption and
// history removal compare the schema with it exactly (VerifyStructure), on
// top of the RC2 checks above.
//
//go:embed testdata/rc2_catalog_magnetico_ingest.json
var rc2Catalog []byte

func verifyStructure(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error {
	return schemamig.VerifyStructure(ctx, tx, schemamig.FrozenStructure{Catalog: rc2Catalog}, mode)
}
