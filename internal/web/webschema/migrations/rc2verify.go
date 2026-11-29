package migrations

// The frozen 0.8.0-rc2 verifier of the magnetico_web schema (plan §4): a copy
// of webschema's RC2 structural inspection (internal/web/webschema/verify.go
// and expect.go at e73dfb3f) with its literal expectations. Role privileges
// are not part of it: they stay a runtime check of the services.

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/skobkin/magnetico-web/internal/schemamig"
)

// rc2Version is the only magnetico_web.web_version row RC2 accepted.
const rc2Version = 1

// verifyRC2 accepts exactly the structure the 0.8.0-rc2 inspection accepted.
// It sets search_path = pg_catalog for the rest of the transaction, as RC2
// did, so deparsed definitions are fully qualified. In RC2IgnoreHistory mode
// schema_migrations is left out.
func verifyRC2(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error {
	if _, err := tx.Exec(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
		return err
	}
	st, details, err := inspect(ctx, tx, mode)
	if err != nil {
		return err
	}
	switch st {
	case stateAbsent:
		return errors.New("the magnetico_web schema does not exist")
	case stateNoVersion, stateBad:
		return errors.New(strings.Join(details, "; "))
	}
	return verifyStructure(ctx, tx, mode)
}

// querier is the subset of pgx.Tx / pgx.Conn used here.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

type state int

const (
	stateAbsent    state = iota // no magnetico_web schema
	stateNoVersion              // schema exists, web_version table does not
	stateBad                    // structure differs from version 1
	stateOK
)

// inspect is the targeted, read-only catalog check of the version-1 structure
// (not a generic schema-diff): relation inventory, columns, constraints,
// indexes, row-level security, unexpected triggers and the exact version row.
// The caller must have set search_path = pg_catalog in the transaction so the
// deparsed definitions are fully qualified and independent of the session.
func inspect(ctx context.Context, q querier, mode schemamig.RC2Mode) (state, []string, error) {
	var hasSchema, hasVersion bool
	if err := q.QueryRow(ctx, `SELECT to_regnamespace('magnetico_web') IS NOT NULL,
        to_regclass('magnetico_web.web_version') IS NOT NULL`).Scan(&hasSchema, &hasVersion); err != nil {
		return 0, nil, err
	}
	if !hasSchema {
		return stateAbsent, nil, nil
	}
	if !hasVersion {
		return stateNoVersion, []string{"magnetico_web.web_version absent"}, nil
	}

	skip := func(table string) bool { return mode == schemamig.RC2IgnoreHistory && table == "schema_migrations" }
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	// 1. Relation inventory.
	rows, err := q.Query(ctx, `SELECT c.relname, c.relkind::text, c.relrowsecurity, c.relpersistence::text
        FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'magnetico_web' AND c.relkind NOT IN ('i','I','S') ORDER BY 1`)
	if err != nil {
		return 0, nil, err
	}
	found := map[string]bool{}
	for rows.Next() {
		var name, kind, persistence string
		var rls bool
		if err := rows.Scan(&name, &kind, &rls, &persistence); err != nil {
			rows.Close()
			return 0, nil, err
		}
		if skip(name) {
			continue
		}
		found[name] = true
		switch {
		case !isExpectedTable(name):
			add("unexpected relation magnetico_web.%s (kind %s)", name, kind)
		case kind != "r":
			add("magnetico_web.%s is not an ordinary table (kind %s)", name, kind)
		case rls:
			add("magnetico_web.%s has row-level security enabled", name)
		case persistence != "p":
			add("magnetico_web.%s is not a permanent table", name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	for _, t := range tableNames() {
		if !found[t] {
			add("missing table magnetico_web.%s", t)
		}
	}

	// 2. Columns: exact set, type, nullability, identity, generated, default.
	rows, err = q.Query(ctx, `SELECT c.relname, a.attname, format_type(a.atttypid, a.atttypmod),
            a.attnotnull, a.attidentity::text, a.attgenerated::text, COALESCE(pg_get_expr(d.adbin, d.adrelid), '')
        FROM pg_attribute a
        JOIN pg_class c ON c.oid = a.attrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
        WHERE n.nspname = 'magnetico_web' AND c.relkind = 'r' AND a.attnum > 0 AND NOT a.attisdropped
        ORDER BY 1, a.attnum`)
	if err != nil {
		return 0, nil, err
	}
	gotCols := map[string]colSpec{}
	for rows.Next() {
		var table string
		var c colSpec
		if err := rows.Scan(&table, &c.name, &c.typ, &c.notNull, &c.identity, &c.generated, &c.def); err != nil {
			rows.Close()
			return 0, nil, err
		}
		c.def = normalize(c.def)
		gotCols[table+"."+c.name] = c
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	wantCols := map[string]colSpec{}
	for _, t := range expectedTables {
		for _, c := range t.cols {
			wantCols[t.name+"."+c.name] = c
		}
	}
	for key, want := range wantCols {
		got, ok := gotCols[key]
		switch {
		case !found[strings.SplitN(key, ".", 2)[0]]:
			// the missing table is already reported
		case !ok:
			add("missing column magnetico_web.%s", key)
		case got != want:
			add("column magnetico_web.%s differs", key)
		}
	}
	for key := range gotCols {
		if _, ok := wantCols[key]; !ok && isExpectedTable(strings.SplitN(key, ".", 2)[0]) {
			add("unexpected column magnetico_web.%s", key)
		}
	}

	// 3. Constraints (NOT NULL constraints of newer servers are covered by
	// the attnotnull check above and excluded here).
	rows, err = q.Query(ctx, `SELECT c.relname, k.conname, k.convalidated, k.condeferrable, pg_get_constraintdef(k.oid)
        FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'magnetico_web' AND k.contype IN ('p','u','f','c','x','t') ORDER BY 1, 2`)
	if err != nil {
		return 0, nil, err
	}
	gotCons := map[string]string{}
	for rows.Next() {
		var table, name, def string
		var validated, deferrable bool
		if err := rows.Scan(&table, &name, &validated, &deferrable, &def); err != nil {
			rows.Close()
			return 0, nil, err
		}
		if skip(table) {
			continue
		}
		key := table + "." + name
		switch {
		case !validated:
			add("constraint magnetico_web.%s is NOT VALID", key)
		case deferrable:
			add("constraint magnetico_web.%s is deferrable", key)
		}
		gotCons[key] = normalize(def)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	for key, want := range expectedConstraints {
		got, ok := gotCons[key]
		switch {
		case !found[strings.SplitN(key, ".", 2)[0]]:
		case !ok:
			add("missing constraint magnetico_web.%s", key)
		case got != want:
			add("constraint magnetico_web.%s differs", key)
		}
	}
	for key := range gotCons {
		if _, ok := expectedConstraints[key]; !ok {
			add("unexpected constraint magnetico_web.%s", key)
		}
	}

	// 4. Indexes (including those backing constraints), by name.
	rows, err = q.Query(ctx, `SELECT t.relname, i.relname, x.indisvalid, x.indisready, pg_get_indexdef(i.oid)
        FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class t ON t.oid = x.indrelid
        JOIN pg_namespace n ON n.oid = t.relnamespace
        WHERE n.nspname = 'magnetico_web' ORDER BY 1, 2`)
	if err != nil {
		return 0, nil, err
	}
	gotIdx := map[string]string{}
	for rows.Next() {
		var table, name, def string
		var valid, ready bool
		if err := rows.Scan(&table, &name, &valid, &ready, &def); err != nil {
			rows.Close()
			return 0, nil, err
		}
		if skip(table) {
			continue
		}
		key := table + "." + name
		if !valid || !ready {
			add("index magnetico_web.%s is not valid", key)
		}
		gotIdx[key] = normalize(def)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	for key, want := range expectedIndexes {
		got, ok := gotIdx[key]
		switch {
		case !found[strings.SplitN(key, ".", 2)[0]]:
		case !ok:
			add("missing index magnetico_web.%s", key)
		case got != want:
			add("index magnetico_web.%s differs", key)
		}
	}
	for key := range gotIdx {
		if _, ok := expectedIndexes[key]; !ok {
			add("unexpected index magnetico_web.%s", key)
		}
	}

	// 5. Triggers: the design has none; a foreign one could change writes.
	rows, err = q.Query(ctx, `SELECT c.relname, t.tgname
        FROM pg_trigger t JOIN pg_class c ON c.oid = t.tgrelid JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'magnetico_web' AND NOT t.tgisinternal ORDER BY 1, 2`)
	if err != nil {
		return 0, nil, err
	}
	for rows.Next() {
		var table, name string
		if err := rows.Scan(&table, &name); err != nil {
			rows.Close()
			return 0, nil, err
		}
		if skip(table) {
			continue
		}
		add("unexpected trigger %s on magnetico_web.%s", name, table)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}

	// 6. Version rows, only if the version table has its expected shape.
	if !versionTableDamaged(problems) {
		rows, err = q.Query(ctx, `SELECT version FROM magnetico_web.web_version ORDER BY 1`)
		if err != nil {
			return 0, nil, err
		}
		var versions []int32
		for rows.Next() {
			var v int32
			if err := rows.Scan(&v); err != nil {
				rows.Close()
				return 0, nil, err
			}
			versions = append(versions, v)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, nil, err
		}
		if len(versions) != 1 || versions[0] != rc2Version {
			add("magnetico_web.web_version rows %v, want exactly [%d]", versions, rc2Version)
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		return stateBad, problems, nil
	}
	return stateOK, nil, nil
}

func versionTableDamaged(problems []string) bool {
	for _, p := range problems {
		if strings.Contains(p, "magnetico_web.web_version.") || strings.Contains(p, "table magnetico_web.web_version") ||
			strings.Contains(p, "column magnetico_web.web_version") {
			return true
		}
	}
	return false
}

func normalize(s string) string { return strings.Join(strings.Fields(s), " ") }

// colSpec is the expected shape of one column.
type colSpec struct {
	name      string
	typ       string // format_type
	notNull   bool
	identity  string // attidentity: "a" (GENERATED ALWAYS) or ""
	generated string // attgenerated: always ""
	def       string // normalized pg_get_expr of the default, "" if none
}

type tableSpec struct {
	name string
	cols []colSpec
}

const (
	tBigint = "bigint"
	tInt    = "integer"
	tText   = "text"
	tBytea  = "bytea"
	tTstz   = "timestamp with time zone"
	tBool   = "boolean"
	tJSONB  = "jsonb"
)

func id() colSpec { return colSpec{name: "id", typ: tBigint, notNull: true, identity: "a"} }

func col(name, typ string) colSpec {
	return colSpec{name: name, typ: typ}
}

func nn(name, typ string) colSpec { return colSpec{name: name, typ: typ, notNull: true} }

func nnDef(name, typ, def string) colSpec {
	return colSpec{name: name, typ: typ, notNull: true, def: def}
}

var expectedTables = []tableSpec{
	{"web_version", []colSpec{nn("version", tInt), nnDef("applied_on", tTstz, "now()")}},
	{"users", []colSpec{
		id(), nn("username", tText), col("email", tText), col("email_verified_at", tTstz), col("password_hash", tText),
		nnDef("active", tBool, "true"), nnDef("role", tText, "'user'::text"), nnDef("created_at", tTstz, "now()"),
		col("password_changed_at", tTstz), col("last_login_at", tTstz),
	}},
	{"sessions", []colSpec{
		nn("token_hash", tBytea), nn("user_id", tBigint), nnDef("created_at", tTstz, "now()"),
		nnDef("last_seen_at", tTstz, "now()"), nn("expires_at", tTstz), nn("remember", tBool),
	}},
	{"api_tokens", []colSpec{
		id(), nn("token_hash", tBytea), nn("user_id", tBigint), col("label", tText), nnDef("created_at", tTstz, "now()"),
		col("last_used_at", tTstz), col("expires_at", tTstz), col("revoked_at", tTstz),
	}},
	{"rss_tokens", []colSpec{
		id(), nn("token_hash", tBytea), nn("user_id", tBigint), col("label", tText), nnDef("created_at", tTstz, "now()"),
		col("last_used_at", tTstz), col("expires_at", tTstz), col("revoked_at", tTstz), nnDef("legacy", tBool, "false"),
	}},
	{"invites", []colSpec{
		id(), nn("owner_id", tBigint), nn("code", tText), col("used_by", tBigint), col("used_at", tTstz),
		nnDef("created_at", tTstz, "now()"), col("expires_at", tTstz), col("revoked_at", tTstz),
	}},
	{"one_time_tokens", []colSpec{
		nn("token_hash", tBytea), nn("user_id", tBigint), nn("purpose", tText), col("email", tText),
		nnDef("created_at", tTstz, "now()"), nn("expires_at", tTstz),
	}},
	{"trackers", []colSpec{
		id(), nn("url", tText), nn("position", tInt), nnDef("created_at", tTstz, "now()"), nnDef("updated_at", tTstz, "now()"),
	}},
	{"settings", []colSpec{nn("key", tText), nn("value", tJSONB), nnDef("updated_at", tTstz, "now()")}},
}

func tableNames() []string {
	out := make([]string, len(expectedTables))
	for i, t := range expectedTables {
		out[i] = t.name
	}
	return out
}

func isExpectedTable(name string) bool {
	for _, t := range expectedTables {
		if t.name == name {
			return true
		}
	}
	return false
}

// expectedConstraints and expectedIndexes are keyed "table.name" and hold the
// whitespace-normalized PostgreSQL deparse of each definition, baselined on
// PostgreSQL 17 (the supported minimum) with search_path = pg_catalog.
var expectedConstraints = map[string]string{ //nolint:gosec // G101: deparsed constraint definitions of the web schema, not credentials
	"api_tokens.api_tokens_label_length":                    "CHECK (((label IS NULL) OR ((char_length(label) >= 1) AND (char_length(label) <= 100))))",
	"api_tokens.api_tokens_pkey":                            "PRIMARY KEY (id)",
	"api_tokens.api_tokens_token_hash_key":                  "UNIQUE (token_hash)",
	"api_tokens.api_tokens_token_hash_len":                  "CHECK ((octet_length(token_hash) = 32))",
	"api_tokens.api_tokens_user_fkey":                       "FOREIGN KEY (user_id) REFERENCES magnetico_web.users(id)",
	"invites.invites_code_format":                           "CHECK ((code ~ '^[A-Za-z0-9_-]{22,64}$'::text))",
	"invites.invites_code_key":                              "UNIQUE (code)",
	"invites.invites_owner_fkey":                            "FOREIGN KEY (owner_id) REFERENCES magnetico_web.users(id)",
	"invites.invites_pkey":                                  "PRIMARY KEY (id)",
	"invites.invites_used_at_needs_used_by":                 "CHECK (((used_at IS NULL) OR (used_by IS NOT NULL)))",
	"invites.invites_used_by_fkey":                          "FOREIGN KEY (used_by) REFERENCES magnetico_web.users(id)",
	"one_time_tokens.one_time_tokens_email_iff_verify":      "CHECK (((purpose = 'email_verify'::text) = (email IS NOT NULL)))",
	"one_time_tokens.one_time_tokens_email_length":          "CHECK (((email IS NULL) OR ((char_length(email) >= 3) AND (char_length(email) <= 254))))",
	"one_time_tokens.one_time_tokens_expiry_after_creation": "CHECK ((expires_at > created_at))",
	"one_time_tokens.one_time_tokens_pkey":                  "PRIMARY KEY (token_hash)",
	"one_time_tokens.one_time_tokens_purpose_check":         "CHECK ((purpose = ANY (ARRAY['setup'::text, 'reset'::text, 'email_verify'::text])))",
	"one_time_tokens.one_time_tokens_token_hash_len":        "CHECK ((octet_length(token_hash) = 32))",
	"one_time_tokens.one_time_tokens_user_fkey":             "FOREIGN KEY (user_id) REFERENCES magnetico_web.users(id)",
	"rss_tokens.rss_tokens_label_length":                    "CHECK (((label IS NULL) OR ((char_length(label) >= 1) AND (char_length(label) <= 100))))",
	"rss_tokens.rss_tokens_pkey":                            "PRIMARY KEY (id)",
	"rss_tokens.rss_tokens_token_hash_key":                  "UNIQUE (token_hash)",
	"rss_tokens.rss_tokens_token_hash_len":                  "CHECK ((octet_length(token_hash) = 32))",
	"rss_tokens.rss_tokens_user_fkey":                       "FOREIGN KEY (user_id) REFERENCES magnetico_web.users(id)",
	"sessions.sessions_expiry_after_creation":               "CHECK ((expires_at > created_at))",
	"sessions.sessions_pkey":                                "PRIMARY KEY (token_hash)",
	"sessions.sessions_token_hash_len":                      "CHECK ((octet_length(token_hash) = 32))",
	"sessions.sessions_user_fkey":                           "FOREIGN KEY (user_id) REFERENCES magnetico_web.users(id)",
	"settings.settings_key_format":                          "CHECK ((key ~ '^[a-z][a-z0-9_.-]{0,99}$'::text))",
	"settings.settings_pkey":                                "PRIMARY KEY (key)",
	"trackers.trackers_pkey":                                "PRIMARY KEY (id)",
	"trackers.trackers_position_positive":                   "CHECK ((\"position\" > 0))",
	"trackers.trackers_url_format":                          "CHECK (((char_length(url) <= 2048) AND (url ~* '^(udp|https?|wss?)://[^[:space:]]+$'::text)))",
	"trackers.trackers_url_key":                             "UNIQUE (url)",
	"users.users_email_length":                              "CHECK (((email IS NULL) OR ((char_length(email) >= 3) AND (char_length(email) <= 254))))",
	"users.users_password_hash_nonempty":                    "CHECK (((password_hash IS NULL) OR (password_hash <> ''::text)))",
	"users.users_pkey":                                      "PRIMARY KEY (id)",
	"users.users_role_check":                                "CHECK ((role = ANY (ARRAY['user'::text, 'admin'::text])))",
	"users.users_username_key":                              "UNIQUE (username)",
	"users.users_username_length":                           "CHECK (((char_length(username) >= 1) AND (char_length(username) <= 25)))",
	"users.users_verified_needs_email":                      "CHECK (((email_verified_at IS NULL) OR (email IS NOT NULL)))",
	"web_version.web_version_pkey":                          "PRIMARY KEY (version)",
}

var expectedIndexes = map[string]string{ //nolint:gosec // G101: deparsed index definitions of the web schema, not credentials
	"api_tokens.api_tokens_pkey":                   "CREATE UNIQUE INDEX api_tokens_pkey ON magnetico_web.api_tokens USING btree (id)",
	"api_tokens.api_tokens_token_hash_key":         "CREATE UNIQUE INDEX api_tokens_token_hash_key ON magnetico_web.api_tokens USING btree (token_hash)",
	"api_tokens.api_tokens_user_id_idx":            "CREATE INDEX api_tokens_user_id_idx ON magnetico_web.api_tokens USING btree (user_id)",
	"invites.invites_code_key":                     "CREATE UNIQUE INDEX invites_code_key ON magnetico_web.invites USING btree (code)",
	"invites.invites_owner_id_idx":                 "CREATE INDEX invites_owner_id_idx ON magnetico_web.invites USING btree (owner_id)",
	"invites.invites_pkey":                         "CREATE UNIQUE INDEX invites_pkey ON magnetico_web.invites USING btree (id)",
	"one_time_tokens.one_time_tokens_one_per_kind": "CREATE UNIQUE INDEX one_time_tokens_one_per_kind ON magnetico_web.one_time_tokens USING btree (user_id, ((purpose = 'email_verify'::text)))",
	"one_time_tokens.one_time_tokens_pkey":         "CREATE UNIQUE INDEX one_time_tokens_pkey ON magnetico_web.one_time_tokens USING btree (token_hash)",
	"rss_tokens.rss_tokens_pkey":                   "CREATE UNIQUE INDEX rss_tokens_pkey ON magnetico_web.rss_tokens USING btree (id)",
	"rss_tokens.rss_tokens_token_hash_key":         "CREATE UNIQUE INDEX rss_tokens_token_hash_key ON magnetico_web.rss_tokens USING btree (token_hash)",
	"rss_tokens.rss_tokens_user_id_idx":            "CREATE INDEX rss_tokens_user_id_idx ON magnetico_web.rss_tokens USING btree (user_id)",
	"sessions.sessions_pkey":                       "CREATE UNIQUE INDEX sessions_pkey ON magnetico_web.sessions USING btree (token_hash)",
	"sessions.sessions_user_id_idx":                "CREATE INDEX sessions_user_id_idx ON magnetico_web.sessions USING btree (user_id)",
	"settings.settings_pkey":                       "CREATE UNIQUE INDEX settings_pkey ON magnetico_web.settings USING btree (key)",
	"trackers.trackers_pkey":                       "CREATE UNIQUE INDEX trackers_pkey ON magnetico_web.trackers USING btree (id)",
	"trackers.trackers_url_key":                    "CREATE UNIQUE INDEX trackers_url_key ON magnetico_web.trackers USING btree (url)",
	"users.users_pkey":                             "CREATE UNIQUE INDEX users_pkey ON magnetico_web.users USING btree (id)",
	"users.users_username_key":                     "CREATE UNIQUE INDEX users_username_key ON magnetico_web.users USING btree (username)",
	"users.users_verified_email_key":               "CREATE UNIQUE INDEX users_verified_email_key ON magnetico_web.users USING btree (lower(email)) WHERE (email_verified_at IS NOT NULL)",
	"web_version.web_version_pkey":                 "CREATE UNIQUE INDEX web_version_pkey ON magnetico_web.web_version USING btree (version)",
}

// rc2Catalog is the frozen catalog snapshot of the 0.8.0-rc2 structure (the
// same file the baseline test compares the baseline with). Adoption and
// history removal compare the schema with it exactly (VerifyStructure), on
// top of the RC2 checks above.
//
//go:embed testdata/rc2_catalog_magnetico_web.json
var rc2Catalog []byte

func verifyStructure(ctx context.Context, tx pgx.Tx, mode schemamig.RC2Mode) error {
	return schemamig.VerifyStructure(ctx, tx, schemamig.FrozenStructure{Catalog: rc2Catalog}, mode)
}
