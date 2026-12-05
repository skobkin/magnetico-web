package cli

// End-to-end tests of the versioned schema migrations (#73, plan §15) through
// the real binary. "The next release" is the same code built with the
// test-only tag schemamig_synthetic, which adds one additive migration per
// schema (2099_01_01_000000__synthetic_e2e_<schema>); release builds never set
// it. An "0.8.0-rc2 database" is built from the frozen baselines without
// migration history, which is byte for byte what 0.8.0-rc2 created
// (persistence/migrations and friends pin it against the RC2 catalogs).

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
	"github.com/skobkin/magnetico-web/internal/schemaset"
	"github.com/skobkin/magnetico-web/internal/testkit"
)

const syntheticTag = "schemamig_synthetic"

var allSchemas = []string{"magneticod", "magnetico_ingest", "magnetico_stats", "magnetico_web", "magnetico_migration"}

func syntheticID(schema string) string { return "2099_01_01_000000__synthetic_e2e_" + schema }

func baselineID(schema string) string { return "2026_11_28_161112__rc2_baseline_" + schema }

// laterIDs lists the real migrations of this release after a schema's
// baseline, each preceded by a comma (the synthetic migrations are not
// compiled into the test binary itself).
func laterIDs(schema string) string {
	var b strings.Builder
	for _, m := range schemaset.Lookup(schema).Migrations()[1:] {
		b.WriteString("," + m.ID())
	}
	return b.String()
}

func nextReleaseBinary(t *testing.T) string { t.Helper(); return testkit.Binary(t, syntheticTag) }

func sqlRun(t *testing.T, dsn string, stmts ...string) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for _, s := range stmts {
		if _, err := conn.Exec(ctx, s); err != nil {
			t.Fatalf("%.80s: %v", s, err)
		}
	}
}

func sqlStrings(t *testing.T, dsn, query string, args ...any) []string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// baselineStatements reads one schema's frozen RC2 baseline from its source.
func baselineStatements(t *testing.T, schema string) []string {
	t.Helper()
	dir := map[string]string{
		"magneticod": "persistence/migrations", "magnetico_ingest": "internal/ingest/pgqueue/migrations",
		"magnetico_stats": "internal/opstats/migrations", "magnetico_web": "internal/web/webschema/migrations",
		"magnetico_migration": "internal/migration/state/migrations",
	}[schema]
	return schemacatalog.BaselineStatements(t, filepath.Join(testkit.ModuleRoot(t), dir, baselineID(schema)+".go"))
}

// rc2Database is a disposable database with every schema exactly as
// 0.8.0-rc2 created it and real-shaped rows in each: torrents with a blob,
// accounts, invitations, sessions, API and RSS tokens, a crawler, a queued
// (not yet due) and a quarantined record, statistics buckets and crawler
// activity, a completed legacy migration run with an error record.
func rc2Database(t *testing.T) string {
	t.Helper()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	for _, s := range allSchemas {
		sqlRun(t, dsn, baselineStatements(t, s)...)
	}
	sqlRun(t, dsn,
		`INSERT INTO magneticod.torrents (info_hash, name, total_size, discovered_on, file_count) VALUES
		 ('\x0000000000000000000000000000000000000001', 'single.iso', 700, 1700000000, 1),
		 ('\x0000000000000000000000000000000000000002', 'multi', 30, 1700000100, 3)`,
		`INSERT INTO magneticod.torrent_file_blobs (torrent_id, data) SELECT id, '\x01020304'::bytea FROM magneticod.torrents WHERE name = 'multi'`,
		`INSERT INTO magnetico_web.users (username, email, role, password_hash) VALUES ('alice', 'alice@example.org', 'admin', 'h1'), ('bob', NULL, 'user', NULL)`,
		`INSERT INTO magnetico_web.invites (owner_id, code) SELECT id, 'AAAAAAAAAAAAAAAAAAAAAA' FROM magnetico_web.users WHERE username = 'alice'`,
		`INSERT INTO magnetico_web.sessions (token_hash, user_id, expires_at, remember)
		 SELECT '\x0000000000000000000000000000000000000000000000000000000000000001'::bytea, id, now() + interval '1 day', true FROM magnetico_web.users WHERE username = 'alice'`,
		`INSERT INTO magnetico_web.api_tokens (token_hash, user_id, label)
		 SELECT '\x0000000000000000000000000000000000000000000000000000000000000002'::bytea, id, 'cli' FROM magnetico_web.users WHERE username = 'alice'`,
		`INSERT INTO magnetico_web.rss_tokens (token_hash, user_id, legacy)
		 SELECT '\x0000000000000000000000000000000000000000000000000000000000000003'::bytea, id, true FROM magnetico_web.users WHERE username = 'bob'`,
		`INSERT INTO magnetico_ingest.crawlers (crawler_id, name, token_hash) VALUES
		 ('00000000-0000-4000-8000-000000000001', 'crawler-a', '\x0000000000000000000000000000000000000000000000000000000000000004')`,
		`INSERT INTO magnetico_ingest.queue (info_hash, format, payload, payload_bytes, next_attempt_at)
		 VALUES ('\x00000000000000000000000000000000000000aa', 1, '\x7b7d', 2, now() + interval '30 days')`,
		`INSERT INTO magnetico_ingest.quarantine (info_hash, format, payload, payload_bytes, reason_code, attempts, received_at)
		 VALUES ('\x00000000000000000000000000000000000000bb', 1, '\x7b7d', 2, 'invalid_metadata', 1, now())`,
		`INSERT INTO magnetico_stats.agg_hour (bucket_start, records_received) VALUES ('2026-11-01T10:00:00Z', 42)`,
		`INSERT INTO magnetico_stats.agg_day (bucket_start, records_received) VALUES ('2026-11-01T00:00:00Z', 42)`,
		`INSERT INTO magnetico_stats.crawler_activity (crawler_id, first_seen_at, last_seen_at, records_received)
		 VALUES ('00000000-0000-4000-8000-000000000001', now(), now(), 42)`,
		`INSERT INTO magnetico_migration.progress (run_id, phase, source_fingerprint, source_adapter, contract_version, codec_profile,
		   expected_total, source_min_id, source_max_id, source_file_rows, last_processed_id, scanned_count, success_count,
		   error_count, defer_indexes, options)
		 VALUES ('00000000-0000-4000-8000-0000000000aa', 'import_complete', '{}', 'magnetico-v0.12.0', 1, 'default',
		   3, 1, 3, 3, 3, 3, 2, 1, false, '{}')`,
		`INSERT INTO magnetico_migration.errors (run_id, scope, source_id, stage, category, code)
		 VALUES ('00000000-0000-4000-8000-0000000000aa', 'record', 3, 'validate', 'integrity', 'test_error')`,
	)
	return dsn
}

// rc2Columns records, per table of every schema, the columns of the
// 0.8.0-rc2 structure (the history table excluded).
func rc2Columns(t *testing.T, dsn string) map[string][]string {
	t.Helper()
	cols := map[string][]string{}
	for _, l := range sqlStrings(t, dsn, `SELECT table_schema || '.' || table_name || ' ' || column_name FROM information_schema.columns
WHERE table_schema = ANY($1) AND table_name <> 'schema_migrations' ORDER BY table_schema, table_name, ordinal_position`, allSchemas) {
		tbl, col, _ := strings.Cut(l, " ")
		cols[tbl] = append(cols[tbl], col)
	}
	return cols
}

// digests are the row count and an ordered content digest of every RC2 table,
// over its RC2 columns (a column a later migration adds is not part of it).
func digests(t *testing.T, dsn string, cols map[string][]string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for tbl, cs := range cols {
		quoted := make([]string, len(cs))
		for i, c := range cs {
			quoted[i] = pgtest.QuoteIdent(c) + "::text"
		}
		// A PostgreSQL function takes at most 100 arguments and the telemetry
		// series tables have 128 columns: join groups of at most 90.
		var groups []string
		for len(quoted) > 0 {
			n := min(len(quoted), 90)
			groups = append(groups, "concat_ws('|', "+strings.Join(quoted[:n], ", ")+")")
			quoted = quoted[n:]
		}
		parts := strings.SplitN(tbl, ".", 2)
		q := fmt.Sprintf(`SELECT count(*)::text || ' ' || COALESCE(md5(string_agg(r, E'\n' ORDER BY r)), '') FROM
  (SELECT concat_ws('|', %s) AS r FROM %s.%s) s`, strings.Join(groups, ", "), pgtest.QuoteIdent(parts[0]), pgtest.QuoteIdent(parts[1]))
		out[tbl] = sqlStrings(t, dsn, q)[0]
	}
	return out
}

func requireDigests(t *testing.T, what string, before, after map[string]string) {
	t.Helper()
	var keys []string
	for k := range before {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if before[k] != after[k] {
			t.Errorf("%s: %s changed: %s -> %s", what, k, before[k], after[k])
		}
	}
}

func historyOf(t *testing.T, dsn, schema string) string {
	t.Helper()
	if sqlStrings(t, dsn, `SELECT (to_regclass($1) IS NOT NULL)::text`, schema+".schema_migrations")[0] != "true" {
		return "no history"
	}
	return strings.Join(sqlStrings(t, dsn, `SELECT id || CASE WHEN adopted THEN ' adopted' ELSE '' END FROM `+schema+`.schema_migrations ORDER BY id`), ",")
}

// runBin runs one command to completion (stdout and stderr together).
func runBin(t *testing.T, bin string, env []string, args ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = webEnv(env...)
	out, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		return string(out), ee.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(out), 0
}

func migrateCmd(t *testing.T, bin, dsn string, args ...string) (string, int) {
	t.Helper()
	if len(args) > 1 && args[0] == "schema" && args[1] == "down" {
		waitNoSessions(t, dsn)
	}
	return runBin(t, bin, []string{"MAGNETICO_MIGRATE_DATABASE=" + dsn}, append([]string{"migrate"}, args...)...)
}

// waitNoSessions waits until nothing is connected to the database of dsn. A
// rollback refuses while other sessions are connected, and the backend of a
// closed connection or of an exited process ends asynchronously.
func waitNoSessions(t *testing.T, dsn string) {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := pgtest.IntegrationCluster(t).AdminDSN // not one of the counted sessions
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		n := sqlStrings(t, admin, `SELECT count(*)::text FROM pg_stat_activity WHERE datname = $1 AND backend_type = 'client backend'`, cfg.Database)[0]
		if n == "0" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s sessions still connected to %s", n, cfg.Database)
		}
	}
}

// startIngest starts `ingest` and waits for its listener. It returns the
// process and its output.
func startIngest(t *testing.T, bin, dsn string, extra ...string) *harnessProc {
	t.Helper()
	p := launchIngest(t, bin, dsn, extra...)
	waitListening(t, p)
	return p
}

// launchIngest starts `ingest` without waiting (statistics collection off, so
// that its writer does not add rows to the compared tables).
func launchIngest(t *testing.T, bin, dsn string, extra ...string) *harnessProc {
	t.Helper()
	addr := freeLoopbackAddr(t)
	return harnessStart(t, bin, append([]string{"MAGNETICO_INGEST_DATABASE=" + dsn, "MAGNETICO_INGEST_LISTEN=" + addr,
		"MAGNETICO_INGEST_STATS_DISABLED=true"}, extra...), "ingest")
}

func waitListening(t *testing.T, p *harnessProc) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !strings.Contains(p.out.String(), "ingest listening on") {
		select {
		case err := <-p.exited:
			t.Fatalf("ingest exited early: %v\n%s", err, p.out.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("ingest did not start:\n%s", p.out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func stopIngest(t *testing.T, p *harnessProc) {
	t.Helper()
	if code := p.terminate(t, 60*time.Second); code != 0 {
		t.Fatalf("ingest exit %d:\n%s", code, p.out.String())
	}
}

func webOnce(t *testing.T, bin, dsn string, extra ...string) (string, int) {
	t.Helper()
	addr := freeLoopbackAddr(t)
	return runBin(t, bin, append([]string{"MAGNETICO_WEB_DATABASE=" + dsn, "MAGNETICO_WEB_LISTEN=" + addr,
		"MAGNETICO_WEB_PUBLIC_URL=http://" + addr}, extra...), "web")
}

func stopWeb(t *testing.T, w *runningWeb) {
	t.Helper()
	_ = w.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-w.exited:
		if err != nil {
			t.Fatalf("web exit: %v\n%s", err, w.out.String())
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("web did not stop:\n%s", w.out.String())
	}
}

// The first upgrade from 0.8.0-rc2 needs nothing manual: the new ingest adopts
// and migrates its schemas, the new web its own, a legacy command (or `migrate
// schema up`) the operational schema; every row of every schema is kept, and
// each history starts with its adopted baseline.
func TestRC2DatabaseUpgradesWithEveryRowKept(t *testing.T) {
	next := nextReleaseBinary(t)
	dsn := rc2Database(t)
	cols := rc2Columns(t, dsn)
	before := digests(t, dsn, cols)

	ing := startIngest(t, next, dsn, "MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=true")
	for _, want := range []string{
		"schema migration magneticod: adopting the existing 0.8.0-rc2 schema as " + baselineID("magneticod"),
		"schema migration magneticod: [ok] " + syntheticID("magneticod"),
		"schema migration magnetico_ingest: [ok] " + syntheticID("magnetico_ingest"),
		"schema migration magnetico_stats: [ok] " + syntheticID("magnetico_stats"),
	} {
		if !strings.Contains(ing.out.String(), want) {
			t.Errorf("ingest log lacks %q:\n%s", want, ing.out.String())
		}
	}
	stopIngest(t, ing)
	web := startWeb(t, next, dsn, "http")
	if !strings.Contains(web.out.String(), syntheticID("magnetico_web")) {
		t.Errorf("web log lacks its migration:\n%s", web.out.String())
	}
	stopWeb(t, web)
	if out, code := migrateCmd(t, next, dsn, "schema", "up", "--schema", "magnetico_migration"); code != 0 {
		t.Fatalf("migrate schema up: %d\n%s", code, out)
	}
	requireDigests(t, "the upgrade", before, digests(t, dsn, cols))
	for _, s := range allSchemas {
		if got, want := historyOf(t, dsn, s), baselineID(s)+" adopted"+laterIDs(s)+","+syntheticID(s); got != want {
			t.Errorf("%s history %q, want %q", s, got, want)
		}
	}
	// A second start writes nothing and says so.
	ing = startIngest(t, next, dsn, "MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=true")
	stopIngest(t, ing)
	if !strings.Contains(ing.out.String(), "schema migration magneticod: up to date (2 migrations)") ||
		strings.Contains(ing.out.String(), "[ok]") {
		t.Errorf("repeated start:\n%s", ing.out.String())
	}
	requireDigests(t, "a repeated start", before, digests(t, dsn, cols))
}

// Container update order (plan §11), each order converging once both run the
// same release, with the data unchanged.
func TestContainerUpgradeOrdersConverge(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)

	t.Run("web first from 0.8.0-rc2", func(t *testing.T) {
		dsn := rc2Database(t)
		cols := rc2Columns(t, dsn)
		before := digests(t, dsn, cols)
		out, code := webOnce(t, current, dsn)
		if code == 0 || !strings.Contains(out, "magneticod belongs to ingest") || !strings.Contains(out, "adoption pending") {
			t.Fatalf("web before ingest: exit %d\n%s", code, out)
		}
		if historyOf(t, dsn, "magnetico_web") != baselineID("magnetico_web")+" adopted"+laterIDs("magnetico_web") {
			t.Fatalf("web adopted its own schema first: %s", historyOf(t, dsn, "magnetico_web"))
		}
		stopIngest(t, startIngest(t, current, dsn, "MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=true"))
		stopWeb(t, startWeb(t, current, dsn, "http"))
		requireDigests(t, "web first", before, digests(t, dsn, cols))
	})

	t.Run("ingest first, later release", func(t *testing.T) {
		dsn := initializedDatabase(t, current)
		stopIngest(t, startIngest(t, next, dsn, "MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=true"))
		// The previous web refuses a magneticod migrated by a newer release
		// (transient, until it is updated)...
		out, code := webOnce(t, current, dsn)
		if code == 0 || !strings.Contains(out, "written by a newer release") {
			t.Fatalf("previous web after the new ingest: exit %d\n%s", code, out)
		}
		// ...and the new web migrates its schema and starts.
		stopWeb(t, startWeb(t, next, dsn, "http"))
	})

	t.Run("web first, later release", func(t *testing.T) {
		dsn := initializedDatabase(t, current)
		out, code := webOnce(t, next, dsn)
		if code == 0 || !strings.Contains(out, syntheticID("magneticod")) || !strings.Contains(out, "magneticod belongs to ingest") {
			t.Fatalf("new web before the new ingest: exit %d\n%s", code, out)
		}
		stopIngest(t, startIngest(t, next, dsn, "MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=true"))
		stopWeb(t, startWeb(t, next, dsn, "http"))
	})
}

// initializedDatabase runs the schema initialisation commands of bin.
func initializedDatabase(t *testing.T, bin string) string {
	t.Helper()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	for _, c := range []string{"schema-init", "ingest-schema-init", "stats-schema-init", "web-schema-init"} {
		if out, code := migrateCmd(t, bin, dsn, c); code != 0 {
			t.Fatalf("migrate %s: %d\n%s", c, code, out)
		}
	}
	return dsn
}

// Several ingest instances of the new release start at once: each migration
// is applied exactly once and every instance starts.
func TestConcurrentIngestInstancesMigrateOnce(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)
	dsn := initializedDatabase(t, current)
	a := launchIngest(t, next, dsn)
	b := launchIngest(t, next, dsn)
	waitListening(t, a)
	waitListening(t, b)
	applied := strings.Count(a.out.String()+b.out.String(), "[ok] "+syntheticID("magneticod"))
	stopIngest(t, a)
	stopIngest(t, b)
	if applied != 1 {
		t.Fatalf("the magneticod migration was applied %d times", applied)
	}
	if got := historyOf(t, dsn, "magneticod"); got != baselineID("magneticod")+","+syntheticID("magneticod") {
		t.Fatalf("history %s", got)
	}
}

// `migrate schema status|up|down` through the binary, including the single
// named rollback, its no-op repetition, the refusals and the history removal.
func TestSchemaMigrationCLI(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)
	dsn := initializedDatabase(t, current)

	out, code := migrateCmd(t, next, dsn, "schema", "status", "--json")
	if code != 1 {
		t.Fatalf("status with pending migrations must exit 1: %d\n%s", code, out)
	}
	var st []struct {
		Schema  string `json:"schema"`
		State   string `json:"state"`
		Pending []struct {
			ID string `json:"id"`
		} `json:"pending"`
	}
	if err := json.Unmarshal([]byte(out[strings.Index(out, "["):]), &st); err != nil || len(st) != 5 {
		t.Fatalf("status JSON: %v\n%s", err, out)
	}
	for _, s := range st {
		wantState := "pending"
		if s.Schema == "magnetico_migration" {
			wantState = "absent"
		}
		if s.State != wantState {
			t.Errorf("%s: state %s, want %s", s.Schema, s.State, wantState)
		}
	}

	if out, code = migrateCmd(t, next, dsn, "schema", "up", "--dry-run"); code != 0 || !strings.Contains(out, "would apply "+syntheticID("magnetico_web")) {
		t.Fatalf("up --dry-run: %d\n%s", code, out)
	}
	if historyOf(t, dsn, "magnetico_web") != baselineID("magnetico_web")+laterIDs("magnetico_web") {
		t.Fatal("the dry run wrote")
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "up"); code != 0 {
		t.Fatalf("up: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "status"); code != 0 {
		t.Fatalf("status after up: %d\n%s", code, out)
	}

	// Rollback: one named migration per command.
	id := syntheticID("magnetico_web")
	if out, code = migrateCmd(t, next, dsn, "schema", "down", id, "--dry-run"); code != 0 || !strings.Contains(out, "would reverse") {
		t.Fatalf("down --dry-run: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", baselineID("magnetico_web")); code == 0 ||
		!strings.Contains(out, "roll back "+id+" first") {
		t.Fatalf("down of a migration that is not the latest: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", "2099_01_01_000000__synthetic_e2e_magnetico_wbe"); code == 0 ||
		!strings.Contains(out, "unknown migration id") {
		t.Fatalf("down of an unknown id: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", id); code != 0 || !strings.Contains(out, "drops the test-only table") ||
		!strings.Contains(out, "[ok] "+id) {
		t.Fatalf("down: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", id); code != 0 || !strings.Contains(out, id+" is not applied; nothing to roll back") {
		t.Fatalf("repeated down: %d\n%s", code, out)
	}
	// This release's own migrations, newest first, then the baseline.
	later := strings.Split(strings.TrimPrefix(laterIDs("magnetico_web"), ","), ",")
	for i := len(later) - 1; i >= 0; i-- {
		if later[i] == "" {
			continue
		}
		if out, code = migrateCmd(t, next, dsn, "schema", "down", later[i]); code != 0 {
			t.Fatalf("down %s: %d\n%s", later[i], code, out)
		}
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", baselineID("magnetico_web")); code == 0 || !strings.Contains(out, "irreversible") {
		t.Fatalf("down of the baseline: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", "--drop-history", "--schema", "magnetico_web"); code != 0 {
		t.Fatalf("drop-history: %d\n%s", code, out)
	}
	if historyOf(t, dsn, "magnetico_web") != "no history" {
		t.Fatal("history still present")
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", "--drop-history", "--schema", "magnetico_web"); code != 0 ||
		!strings.Contains(out, "nothing to remove") {
		t.Fatalf("repeated drop-history: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, next, dsn, "schema", "down", "--drop-history", "--schema", "magneticod"); code == 0 ||
		!strings.Contains(out, syntheticID("magneticod")) {
		t.Fatalf("drop-history with more than the baseline: %d\n%s", code, out)
	}
}

// After a rollback with the newer binary, the previous version starts on the
// restored schemas; after the history removal, every schema is exactly what
// the frozen 0.8.0-rc2 verifier accepts (the real 0.8.0-rc2 binary was
// started on such a database during validation, see the report).
func TestRollbackLetsThePreviousVersionStart(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)
	dsn := initializedDatabase(t, current)
	registerCrawler(t, current, dsn, "rollback")
	if out, code := migrateCmd(t, next, dsn, "schema", "up"); code != 0 {
		t.Fatalf("up: %d\n%s", code, out)
	}
	for _, s := range []string{"magneticod", "magnetico_ingest", "magnetico_stats", "magnetico_web"} {
		if out, code := migrateCmd(t, next, dsn, "schema", "down", syntheticID(s)); code != 0 {
			t.Fatalf("down %s: %d\n%s", s, code, out)
		}
	}
	stopIngest(t, startIngest(t, current, dsn))
	stopWeb(t, startWeb(t, current, dsn, "http"))

	for _, s := range []string{"magneticod", "magnetico_ingest", "magnetico_stats", "magnetico_web"} {
		// Back to the baseline: this release's own migrations first, newest first.
		later := strings.Split(strings.TrimPrefix(laterIDs(s), ","), ",")
		for i := len(later) - 1; i >= 0; i-- {
			if later[i] == "" {
				continue
			}
			if out, code := migrateCmd(t, next, dsn, "schema", "down", later[i]); code != 0 {
				t.Fatalf("down %s: %d\n%s", later[i], code, out)
			}
		}
		if out, code := migrateCmd(t, next, dsn, "schema", "down", "--drop-history", "--schema", s); code != 0 {
			t.Fatalf("drop-history %s: %d\n%s", s, code, out)
		}
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	for _, s := range []string{"magneticod", "magnetico_ingest", "magnetico_stats", "magnetico_web"} {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := schemaset.Lookup(s).Spec().VerifyRC2(ctx, tx, schemamig.RC2Adopt); err != nil {
			t.Errorf("%s after history removal: %v", s, err)
		}
		_ = tx.Rollback(ctx)
	}
}

// Automatic schema migration disabled: an RC2 schema is left untouched with an
// actionable message and a non-zero exit; a role without CREATE gets an early
// privilege error with automatic migration on; after `migrate schema up` by
// the owner, the restricted role starts with automatic migration off.
func TestVerifyOnlyAndRestrictedRoles(t *testing.T) {
	current := buildBinary(t)
	dsn := rc2Database(t)
	cols := rc2Columns(t, dsn)
	before := digests(t, dsn, cols)
	out, code := runBin(t, current, []string{"MAGNETICO_INGEST_DATABASE=" + dsn, "MAGNETICO_INGEST_LISTEN=" + freeLoopbackAddr(t),
		"MAGNETICO_INGEST_SCHEMA_AUTO_MIGRATE=false"}, "ingest")
	if code == 0 || !strings.Contains(out, "adoption pending") || !strings.Contains(out, "automatic schema migration is disabled") ||
		!strings.Contains(out, "migrate schema up --schema magneticod") {
		t.Fatalf("verify-only ingest: exit %d\n%s", code, out)
	}
	if h := historyOf(t, dsn, "magneticod"); h != "no history" {
		t.Fatalf("verify-only wrote: %s", h)
	}
	requireDigests(t, "verify-only", before, digests(t, dsn, cols))

	// A restricted web role: the documented runtime grants, no CREATE.
	role := restrictedWebRole(t, dsn)
	rdsn := roleDSNFor(t, dsn, role)
	out, code = webOnce(t, current, rdsn)
	if code == 0 || !strings.Contains(out, "may not change the schema") || !strings.Contains(out, "migrate schema up --schema magnetico_web") {
		t.Fatalf("restricted web with automatic migration: exit %d\n%s", code, out)
	}
	for _, s := range []string{"magneticod", "magnetico_ingest", "magnetico_stats", "magnetico_web"} {
		if out, code := migrateCmd(t, current, dsn, "schema", "up", "--schema", s); code != 0 {
			t.Fatalf("owner up %s: %d\n%s", s, code, out)
		}
	}
	stopWeb(t, startWeb(t, current, rdsn, "http", "MAGNETICO_WEB_SCHEMA_AUTO_MIGRATE=false"))
	requireDigests(t, "the manual mode", before, digests(t, dsn, cols))
}

// restrictedWebRole creates a login role with the documented web runtime
// grants (docs/web-deployment.md) and nothing else.
func restrictedWebRole(t *testing.T, dsn string) string {
	t.Helper()
	cl := pgtest.IntegrationCluster(t)
	role := "w73rt_" + pgtest.RandomSuffix()
	sqlRun(t, cl.AdminDSN, "CREATE ROLE "+pgtest.QuoteIdent(role)+" LOGIN")
	t.Cleanup(func() {
		ctx := context.Background()
		c, err := pgx.Connect(ctx, cl.AdminDSN)
		if err != nil {
			return
		}
		defer c.Close(ctx)
		_, _ = c.Exec(ctx, `DROP DATABASE IF EXISTS `+pgtest.QuoteIdent(dbNameOf(dsn))+` WITH (FORCE)`)
		_, _ = c.Exec(ctx, `DROP ROLE IF EXISTS `+pgtest.QuoteIdent(role))
	})
	sqlRun(t, dsn,
		`GRANT USAGE ON SCHEMA magneticod, magnetico_web TO `+role,
		`GRANT SELECT ON ALL TABLES IN SCHEMA magneticod TO `+role,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA magneticod GRANT SELECT ON TABLES TO `+role,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA magnetico_web TO `+role,
		`ALTER DEFAULT PRIVILEGES IN SCHEMA magnetico_web GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO `+role)
	return role
}

func dbNameOf(dsn string) string {
	i := strings.LastIndex(dsn, "/")
	name := dsn[i+1:]
	if j := strings.Index(name, "?"); j >= 0 {
		name = name[:j]
	}
	return name
}

func roleDSNFor(t *testing.T, dsn, role string) string {
	t.Helper()
	i := strings.Index(dsn, "://")
	j := strings.Index(dsn[i+3:], "@")
	return dsn[:i+3] + role + dsn[i+3+j:]
}

// Coordination with the legacy data migration (plan §6): a schema migration
// of magneticod is postponed while a legacy operation holds MigrationRun, and
// a legacy command started meanwhile names the schema migration.
func TestSchemaMigrationIsPostponedByALegacyOperation(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)
	dsn := initializedDatabase(t, current)
	ctx := context.Background()
	legacy, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close(ctx)
	if _, err := legacy.Exec(ctx, `SELECT pg_advisory_lock(4048864026886105453)`); err != nil {
		t.Fatal(err)
	}
	out, code := migrateCmd(t, next, dsn, "schema", "up", "--schema", "magneticod")
	if code == 0 || !strings.Contains(out, "a legacy data migration operation is running on this database; the schema migration is postponed") {
		t.Fatalf("up under MigrationRun: %d\n%s", code, out)
	}
	if historyOf(t, dsn, "magneticod") != baselineID("magneticod") {
		t.Fatal("magneticod was migrated under a legacy operation")
	}
	// magnetico_web does not need MigrationRun.
	if out, code = migrateCmd(t, next, dsn, "schema", "up", "--schema", "magnetico_web"); code != 0 {
		t.Fatalf("up of magnetico_web: %d\n%s", code, out)
	}
	out, code = migrateCmd(t, current, dsn, "verify-decode")
	if code == 0 || !strings.Contains(out, "or a schema migration") {
		t.Fatalf("verify-decode under MigrationRun: %d\n%s", code, out)
	}
}

// An import interrupted under one release resumes under the next after
// `migrate schema up` (the authoring rule keeps it resumable), applies the
// pending magnetico_migration migration under its own run lock and passes
// verify-content; the older binary refuses the newer history.
func TestInterruptedImportResumesAcrossASchemaMigration(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)
	src := pgtest.IntegrationCluster(t).TestDatabase(t)
	execSmokeSQL(t, src, smokeSourceDDL)
	execSmokeSQL(t, src, fmt.Sprintf(`
        INSERT INTO magneticod.torrents (id, info_hash, name, total_size, discovered_on)
        SELECT g, decode(lpad(to_hex(g), 40, '0'), 'hex'), 't' || g, 2, 1700000000 + g FROM generate_series(1, %d) g;
        INSERT INTO magneticod.files (torrent_id, path, size) SELECT g, 'f' || g || '.bin', 2 FROM generate_series(1, %d) g;`,
		smokeTorrents, smokeTorrents))
	tgt := pgtest.IntegrationCluster(t).TestDatabase(t)
	if out, code := migrateCmd(t, current, tgt, "schema-init"); code != 0 {
		t.Fatalf("schema-init: %d\n%s", code, out)
	}
	if code := interruptMigrateTorrents(t, current, src, tgt); code != 2 {
		t.Fatalf("interrupted run exit %d, want 2", code)
	}
	if out, code := migrateCmd(t, next, tgt, "schema", "up", "--schema", "magneticod"); code != 0 {
		t.Fatalf("up between interruption and resume: %d\n%s", code, out)
	}
	// The forensic export reads magnetico_migration as it is: its pending
	// schema migration is reported on stderr, never in the export, and not
	// applied.
	export := filepath.Join(t.TempDir(), "export.jsonl")
	out, code := migrateCmd(t, next, tgt, "errors", "export", "--output", export)
	if code != 0 || !strings.Contains(out, "magnetico_migration has 1 pending schema migration(s) ("+syntheticID("magnetico_migration")+")") {
		t.Fatalf("errors export: %d\n%s", code, out)
	}
	if raw, err := os.ReadFile(export); err != nil || strings.Contains(string(raw), "synthetic_e2e") || strings.Contains(string(raw), "pending") {
		t.Fatalf("the export mentions the pending migration (%v):\n%s", err, raw)
	}
	if got := historyOf(t, tgt, "magnetico_migration"); got != baselineID("magnetico_migration") {
		t.Fatalf("the export changed the magnetico_migration history: %s", got)
	}
	if code := runMigrateTorrentsBinary(t, current, src, tgt); code == 0 {
		t.Fatal("the older binary resumed over a newer magneticod history")
	}
	if code := runMigrateTorrentsBinary(t, next, src, tgt); code != 0 {
		t.Fatalf("resume with the next release: exit %d", code)
	}
	if got := historyOf(t, tgt, "magnetico_migration"); got != baselineID("magnetico_migration")+","+syntheticID("magnetico_migration") {
		t.Fatalf("magnetico_migration history %s", got)
	}
	out, code = runBin(t, next, []string{"MAGNETICO_MIGRATE_DATABASE=" + tgt, "MAGNETICO_MIGRATION_SOURCE_DSN=" + src}, "migrate", "verify-content")
	if code != 0 {
		t.Fatalf("verify-content: %d\n%s", code, out)
	}
	if n := smokeTorrentCount(t, tgt); n != smokeTorrents {
		t.Fatalf("torrents %d, want %d", n, smokeTorrents)
	}
}

// Read-only commands never write, adopt or migrate (plan §9), against an
// adoption-pending, a pending and an unknown history.
func TestReadOnlyCommandsWriteNothing(t *testing.T) {
	current := buildBinary(t)
	next := nextReleaseBinary(t)
	pendingDB := rc2Database(t)
	if out, code := migrateCmd(t, current, pendingDB, "schema", "up"); code != 0 { // adopt: now the synthetic ones are pending for next
		t.Fatalf("up: %d\n%s", code, out)
	}
	unknownDB := rc2Database(t)
	if out, code := migrateCmd(t, next, unknownDB, "schema", "up"); code != 0 { // history unknown to current
		t.Fatalf("up: %d\n%s", code, out)
	}
	cases := []struct {
		name string
		dsn  string
		bin  string
	}{
		{"adoption pending", rc2Database(t), current},
		{"pending", pendingDB, next},
		{"unknown history", unknownDB, current},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cols := rc2Columns(t, c.dsn)
			before := digests(t, c.dsn, cols)
			hist := map[string]string{}
			for _, s := range allSchemas {
				hist[s] = historyOf(t, c.dsn, s)
			}
			rels := sqlStrings(t, c.dsn, `SELECT count(*)::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = ANY($1)`, allSchemas)[0]
			outDir := t.TempDir()
			for _, args := range [][]string{
				{"schema", "status"},
				{"schema", "status", "--json"},
				{"schema", "up", "--dry-run"},
				{"schema", "down", syntheticID("magneticod"), "--dry-run"},
				{"schema", "down", "--drop-history", "--schema", "magnetico_web", "--dry-run"},
				{"cleanup"},
				{"errors", "export", "--output", filepath.Join(outDir, "export.jsonl")},
			} {
				out, _ := migrateCmd(t, c.bin, c.dsn, args...)
				t.Logf("%v:\n%s", args, out)
			}
			requireDigests(t, c.name, before, digests(t, c.dsn, cols))
			for _, s := range allSchemas {
				if got := historyOf(t, c.dsn, s); got != hist[s] {
					t.Errorf("%s history %q -> %q", s, hist[s], got)
				}
			}
			if after := sqlStrings(t, c.dsn, `SELECT count(*)::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = ANY($1)`, allSchemas)[0]; after != rels {
				t.Errorf("relations %s -> %s", rels, after)
			}
		})
	}
}

// `migrate schema up` diagnostics: an explicitly selected absent schema fails
// with its initialisation command (a bulk run skips it); a dry run exits
// non-zero when a schema is refused; status names an adoption-pending schema
// once.
func TestSchemaUpDiagnostics(t *testing.T) {
	current := buildBinary(t)
	dsn := initializedDatabase(t, current)

	out, code := migrateCmd(t, current, dsn, "schema", "up", "--schema", "magnetico_migration")
	if code == 0 || !strings.Contains(out, "magnetico_migration: the schema does not exist") ||
		!strings.Contains(out, "migrate torrents") {
		t.Fatalf("up of a selected absent schema: %d\n%s", code, out)
	}
	sqlRun(t, dsn, `DROP SCHEMA magnetico_web CASCADE`)
	if out, code = migrateCmd(t, current, dsn, "schema", "up", "--schema", "magnetico_web"); code == 0 ||
		!strings.Contains(out, "magnetico migrate web-schema-init") {
		t.Fatalf("up of the absent web schema: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, current, dsn, "schema", "up", "--dry-run", "--schema", "magnetico_web"); code == 0 ||
		!strings.Contains(out, "magnetico migrate web-schema-init") {
		t.Fatalf("dry run of the absent web schema: %d\n%s", code, out)
	}
	if out, code = migrateCmd(t, current, dsn, "schema", "up"); code != 0 || !strings.Contains(out, "magnetico_web: absent; skipped") {
		t.Fatalf("bulk up with absent schemas: %d\n%s", code, out)
	}

	// A refused schema (an empty history) fails the dry run.
	sqlRun(t, dsn, `DELETE FROM magnetico_stats.schema_migrations`)
	if out, code = migrateCmd(t, current, dsn, "schema", "up", "--dry-run"); code == 0 ||
		!strings.Contains(out, "magnetico_stats: dry run: refused") || !strings.Contains(out, "the history is empty") {
		t.Fatalf("dry run with a refused schema: %d\n%s", code, out)
	}

	sqlRun(t, dsn, `DROP TABLE magneticod.schema_migrations`)
	out, code = migrateCmd(t, current, dsn, "schema", "status", "--schema", "magneticod")
	if code != 1 || strings.Count(out, "adoption pending") != 1 {
		t.Fatalf("status of an adoption-pending schema: %d\n%s", code, out)
	}
}
