package opstats

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	statsmig "github.com/skobkin/magnetico-web/internal/opstats/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/internal/telemetry"
)

// The telemetry tables follow the inventory exactly (spec §6.2): the living
// definitions are generated from it, and the drift test proves that the
// frozen migration creates the same catalog.
func TestTelemetryTablesFollowTheInventory(t *testing.T) {
	byName := map[string]tableSpec{}
	for _, tb := range telemetryTables {
		byName[tb.name] = tb
	}
	names := func(tb tableSpec) []string {
		var out []string
		for _, c := range tb.cols {
			out = append(out, c.name)
		}
		return out
	}
	series := []string{"crawler_id", "bucket_start", "counter_ms", "reports", "sessions_started", "gap_reports", "session_id", "multi_session", "saturated"}
	for _, c := range telemetry.Counters {
		series = append(series, c.Key)
	}
	for _, g := range telemetry.Gauges {
		series = append(series, g.Key+"_min", g.Key+"_max", g.Key+"_sum", g.Key+"_n")
	}
	for _, tbl := range TelemetrySeriesTables {
		if got := strings.Join(names(byName[tbl]), ","); got != strings.Join(series, ",") {
			t.Errorf("%s columns:\n%s\nwant\n%s", tbl, got, strings.Join(series, ","))
		}
	}
	if n := len(series); n != 128 {
		t.Errorf("a series row has %d columns (spec §6.6: about 130)", n)
	}
	session := []string{"crawler_id", "session_id", "first_received_at", "last_received_at", "last_seq", "last_uptime_ms", "ended", "last_interval_s"}
	for _, c := range telemetry.Counters {
		session = append(session, "c_"+c.Key)
	}
	if got := strings.Join(names(byName[TelemetrySession]), ","); got != strings.Join(session, ",") {
		t.Errorf("session columns: %s", got)
	}
	latest := []string{"crawler_id", "last_report_at", "session_id", "seq", "session_started_at", "uptime_ms", "clock_skew_ms", "ended",
		"build_version", "build_commit", "build_go", "build_os", "build_arch"}
	for _, c := range telemetry.Config {
		latest = append(latest, TelemetryConfigColumn(c.Key))
	}
	for _, g := range telemetry.Gauges {
		latest = append(latest, g.Key+"_last")
	}
	if got := strings.Join(names(byName[TelemetryLatest]), ","); got != strings.Join(latest, ",") {
		t.Errorf("latest columns: %s", got)
	}
	if got := GroupTableNames(GroupTelemetry); len(got) != 6 {
		t.Fatalf("telemetry group: %v", got)
	}
	for _, n := range GroupTableNames(GroupStatistics) {
		if strings.HasPrefix(n, "crawler_telemetry") {
			t.Fatalf("%s is in the statistics group", n)
		}
	}
}

// The column-type pin (spec §6.5): uuid, timestamptz, bigint, smallint and
// boolean only, plus the five build_* text columns.
func TestTelemetryColumnTypePin(t *testing.T) {
	_, pool := newDB(t, true)
	rows, err := pool.Query(bg, `SELECT table_name, column_name, data_type FROM information_schema.columns
WHERE table_schema = 'magnetico_stats' AND table_name LIKE 'crawler_telemetry%'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n, text := 0, 0
	for rows.Next() {
		var table, col, typ string
		if err := rows.Scan(&table, &col, &typ); err != nil {
			t.Fatal(err)
		}
		n++
		switch typ {
		case "uuid", "timestamp with time zone", "bigint", "smallint", "boolean":
		case "text":
			if table != TelemetryLatest || !strings.HasPrefix(col, "build_") {
				t.Errorf("%s.%s is text", table, col)
			}
			text++
		default:
			t.Errorf("%s.%s has type %s", table, col, typ)
		}
	}
	if text != 5 || n < 3*128 {
		t.Fatalf("%d columns, %d text", n, text)
	}
}

func checkViolation(t *testing.T, err error, what string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Errorf("%s: %v, want a CHECK violation", what, err)
	}
}

func TestTelemetryChecksRefuseOutOfRangeRows(t *testing.T) {
	_, pool := newDB(t, true)
	const crawler = "00000000-0000-4000-8000-0000000000aa"
	const session = "00000000-0000-4000-8000-0000000000bb"
	insert := func(table, bucket string) error {
		_, err := pool.Exec(bg, `INSERT INTO magnetico_stats.`+table+` (crawler_id, bucket_start, counter_ms, reports, sessions_started,
gap_reports, session_id, multi_session, saturated, `+telemetryCounterList()+`)
VALUES ($1, $2, 1000, 1, 0, 0, $3, false, 0, `+zeros(telemetry.NumCounters)+`)`, crawler, bucket, session)
		return err
	}
	for _, tc := range []struct{ table, ok, bad string }{
		{TelemetryMinute, "2026-01-01T10:01:00Z", "2026-01-01T10:01:30Z"},
		{Telemetry5Min, "2026-01-01T10:05:00Z", "2026-01-01T10:03:00Z"},
		{TelemetryHour, "2026-01-01T10:00:00Z", "2026-01-01T10:30:00Z"},
	} {
		if err := insert(tc.table, tc.ok); err != nil {
			t.Fatalf("%s: a valid row is refused: %v", tc.table, err)
		}
		checkViolation(t, insert(tc.table, tc.bad), tc.table+" misaligned")
	}
	bucket := "2026-01-01T11:00:00Z"
	ok := func(cols, vals, what string) {
		t.Helper()
		if _, err := pool.Exec(bg, `DELETE FROM magnetico_stats.crawler_telemetry_minute WHERE bucket_start = $1`, bucket); err != nil {
			t.Fatal(err)
		}
		if err := insertWith(pool, crawler, session, bucket, cols, vals); err != nil {
			t.Errorf("%s refused: %v", what, err)
		}
	}
	bad := func(cols, vals, what string) {
		t.Helper()
		if _, err := pool.Exec(bg, `DELETE FROM magnetico_stats.crawler_telemetry_minute WHERE bucket_start = $1`, bucket); err != nil {
			t.Fatal(err)
		}
		checkViolation(t, insertWith(pool, crawler, session, bucket, cols, vals), what)
	}
	ok("counter_ms=4611686018427387904", "", "counter_ms at C")
	bad("counter_ms=4611686018427387905", "", "counter_ms at C+1")
	ok("dht_results=4611686018427387904", "", "counter at C")
	bad("dht_results=4611686018427387905", "", "counter at C+1")
	bad("dht_results=-1", "", "negative counter")
	bad("reports=0", "", "no report")
	ok("leech_active_min=1,leech_active_max=9,leech_active_sum=30,leech_active_n=4", "", "gauge")
	bad("leech_active_min=9,leech_active_max=1,leech_active_sum=30,leech_active_n=4", "", "min > max")
	bad("leech_active_min=1,leech_active_max=9,leech_active_sum=0,leech_active_n=0", "", "n = 0 with values")
	// n > 0 requires both min and max: a NULL would make the range test
	// unknown, which a CHECK alone would accept.
	bad("leech_active_min=NULL,leech_active_max=9,leech_active_sum=30,leech_active_n=4", "", "n > 0 with a NULL min")
	bad("leech_active_min=1,leech_active_max=NULL,leech_active_sum=30,leech_active_n=4", "", "n > 0 with a NULL max")
	bad("leech_active_min=NULL,leech_active_max=NULL,leech_active_sum=30,leech_active_n=4", "", "n > 0 with NULL min and max")
	bad("leech_active_min=NULL,leech_active_max=NULL,leech_active_sum=0,leech_active_n=1", "", "n = 1 with NULL min and max, sum 0")
	ok("leech_active_min=NULL,leech_active_max=NULL,leech_active_sum=0,leech_active_n=0", "", "no sample")
	ok("leech_active_min=0,leech_active_max=17592186044416,leech_active_sum=4611686018427387904,leech_active_n=4611686018427387904", "", "gauge at its bounds")
	bad("leech_active_min=0,leech_active_max=17592186044417,leech_active_sum=1,leech_active_n=1", "", "gauge max at 2^44+1")
	bad("leech_active_min=0,leech_active_max=1,leech_active_sum=4611686018427387905,leech_active_n=1", "", "gauge sum at C+1")

	// The latest snapshot: the signed clock skew and the grammars.
	latest := func(skew int64, commit string, logLevel int) error {
		cols, vals := []string{"crawler_id", "last_report_at", "session_id", "seq", "session_started_at", "uptime_ms", "clock_skew_ms", "ended",
			"build_version", "build_commit", "build_go", "build_os", "build_arch"}, []any{crawler, "2026-01-01T10:00:00Z", session, 1,
			"2026-01-01T09:00:00Z", 3_600_000, skew, false, "0.8.0", commit, "go1.27.4", "linux", "amd64"}
		for _, c := range telemetry.Config {
			cols = append(cols, TelemetryConfigColumn(c.Key))
			switch {
			case c.Kind == telemetry.ConfigBool:
				vals = append(vals, false)
			case c.Kind == telemetry.ConfigLogLevel:
				vals = append(vals, logLevel)
			default:
				vals = append(vals, c.Min)
			}
		}
		ph := make([]string, len(vals))
		for i := range vals {
			ph[i] = "$" + strconv.Itoa(i+1)
		}
		_, err := pool.Exec(bg, `DELETE FROM magnetico_stats.crawler_telemetry_latest`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = pool.Exec(bg, `INSERT INTO magnetico_stats.crawler_telemetry_latest (`+strings.Join(cols, ",")+`) VALUES (`+strings.Join(ph, ",")+`)`, vals...)
		return err
	}
	for _, skew := range []int64{0, -1, -telemetry.ClockSkewMax, telemetry.ClockSkewMax} {
		if err := latest(skew, "unknown", 1); err != nil {
			t.Errorf("clock skew %d refused: %v", skew, err)
		}
	}
	checkViolation(t, latest(-telemetry.ClockSkewMax-1, "unknown", 1), "clock skew below the bound")
	checkViolation(t, latest(telemetry.ClockSkewMax+1, "unknown", 1), "clock skew above the bound")
	checkViolation(t, latest(0, "HEAD", 1), "commit grammar")
	checkViolation(t, latest(0, "unknown", 4), "log level")
}

func telemetryCounterList() string {
	keys := make([]string, telemetry.NumCounters)
	for i, c := range telemetry.Counters {
		keys[i] = c.Key
	}
	return strings.Join(keys, ", ")
}

func zeros(n int) string { return strings.TrimSuffix(strings.Repeat("0, ", n), ", ") }

// insertWith inserts a minute row whose columns default to a valid row and
// are overridden by "col=value,…".
func insertWith(pool *pgxpool.Pool, crawler, session, bucket, overrides, _ string) error {
	vals := map[string]string{"counter_ms": "1000", "reports": "1", "sessions_started": "0", "gap_reports": "0", "multi_session": "false", "saturated": "0"}
	order := []string{"counter_ms", "reports", "sessions_started", "gap_reports", "multi_session", "saturated"}
	for _, c := range telemetry.Counters {
		vals[c.Key] = "0"
		order = append(order, c.Key)
	}
	if overrides != "" {
		for _, kv := range strings.Split(overrides, ",") {
			k, v, _ := strings.Cut(kv, "=")
			if _, ok := vals[k]; !ok {
				order = append(order, k)
			}
			vals[k] = v
		}
	}
	var vs []string
	for _, k := range order {
		vs = append(vs, vals[k])
	}
	_, err := pool.Exec(bg, `INSERT INTO magnetico_stats.crawler_telemetry_minute (crawler_id, bucket_start, session_id, `+
		strings.Join(order, ", ")+`) VALUES ($1, $2, $3, `+strings.Join(vs, ", ")+`)`, crawler, bucket, session)
	return err
}

// Up, down, up: the rollback drops exactly the telemetry tables and keeps the
// statistics; applying it again restores them.
func TestTelemetryMigrationUpDownUp(t *testing.T) {
	dsn, pool := newDB(t, true)
	exec(t, pool, `INSERT INTO magnetico_stats.agg_hour (bucket_start, records_received) VALUES ('2026-01-01T10:00:00Z', 42)`)
	id := statsmig.Set().Migrations()[1].ID()
	if !strings.HasSuffix(id, "__add_crawler_telemetry") {
		t.Fatalf("second migration %s", id)
	}
	reg, err := schemamig.NewRegistry(statsmig.Set())
	if err != nil {
		t.Fatal(err)
	}
	pool.Reset()
	if out, err := schemamig.Rollback(bg, dsn, reg, id, schemamig.RollbackOptions{AllowOtherSessions: true}); err != nil || out != schemamig.RolledBack {
		t.Fatalf("rollback: %v %v", out, err)
	}
	var n int
	if err := pool.QueryRow(bg, `SELECT count(*) FROM pg_class c JOIN pg_namespace s ON s.oid = c.relnamespace
WHERE s.nspname = 'magnetico_stats' AND c.relname LIKE 'crawler_telemetry%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("telemetry relations after the rollback: %d %v", n, err)
	}
	if err := CheckSchema(bg, pool); !errors.Is(err, ErrSchemaPending) {
		t.Fatalf("after the rollback the schema is pending: %v", err)
	}
	if err := InitSchema(bg, dsn); err != nil {
		t.Fatal(err)
	}
	if err := verifyExact(bg, pool); err != nil {
		t.Fatal(err)
	}
	var rr int64
	if err := pool.QueryRow(bg, `SELECT records_received FROM magnetico_stats.agg_hour`).Scan(&rr); err != nil || rr != 42 {
		t.Fatalf("statistics after down and up: %d %v", rr, err)
	}
}

// The privilege groups are independent (spec §6.8).
func TestPrivilegeGroupsAreIndependent(t *testing.T) {
	dsn, pool := newDB(t, true)
	var statsTables, telTables []string
	for _, n := range GroupTableNames(GroupStatistics) {
		statsTables = append(statsTables, "magnetico_stats."+n)
	}
	for _, n := range GroupTableNames(GroupTelemetry) {
		telTables = append(telTables, "magnetico_stats."+n)
	}
	statsOnly := roleDB(t, dsn, pool, `GRANT USAGE ON SCHEMA magnetico_stats TO $ROLE`,
		`GRANT SELECT ON magnetico_stats.schema_migrations TO $ROLE`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON `+strings.Join(statsTables, ", ")+` TO $ROLE`)
	if m, err := MissingPrivileges(bg, statsOnly, RoleIngest, GroupStatistics); err != nil || len(m) != 0 {
		t.Fatalf("statistics group: %v %v", m, err)
	}
	if m, err := MissingPrivileges(bg, statsOnly, RoleIngest, GroupTelemetry); err != nil || !strings.Contains(strings.Join(m, ","), "crawler_telemetry_minute: INSERT") {
		t.Fatalf("telemetry group: %v %v", m, err)
	}
	if m, err := MissingPrivileges(bg, statsOnly, RoleWeb, GroupTelemetry); err != nil || len(m) == 0 {
		t.Fatalf("web telemetry group without grants: %v %v", m, err)
	}
	telOnly := roleDB(t, dsn, pool, `GRANT USAGE ON SCHEMA magnetico_stats TO $ROLE`,
		`GRANT SELECT ON magnetico_stats.schema_migrations, magnetico_stats.stats_version TO $ROLE`,
		`GRANT SELECT ON `+strings.Join(telTables, ", ")+` TO $ROLE`)
	if m, err := MissingPrivileges(bg, telOnly, RoleWeb, GroupTelemetry); err != nil || len(m) != 0 {
		t.Fatalf("web telemetry group: %v %v", m, err)
	}
	if m, err := MissingPrivileges(bg, telOnly, RoleWeb, GroupStatistics); err != nil || len(m) == 0 {
		t.Fatalf("web statistics group: %v %v", m, err)
	}
}
