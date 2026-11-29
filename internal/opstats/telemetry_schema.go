package opstats

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/skobkin/magnetico-web/internal/telemetry"
)

// Group selects one privilege group of magnetico_stats. The ingest statistics
// and crawler telemetry have separate readiness inside an up schema
// (docs/specs/crawler-telemetry-v1.md §6.8): a missing telemetry privilege
// disables only telemetry, and the reverse.
type Group int

const (
	// GroupStatistics: the ingest statistics tables (statistics-v1).
	GroupStatistics Group = iota
	// GroupTelemetry: the six crawler telemetry tables.
	GroupTelemetry
)

// The crawler telemetry tables.
const (
	TelemetryMinute  = "crawler_telemetry_minute"
	Telemetry5Min    = "crawler_telemetry_5min"
	TelemetryHour    = "crawler_telemetry_hour"
	TelemetryState   = "crawler_telemetry_state"
	TelemetrySession = "crawler_telemetry_session"
	TelemetryLatest  = "crawler_telemetry_latest"
)

// TelemetrySeriesTables are the three time-series tables, finest first.
var TelemetrySeriesTables = []string{TelemetryMinute, Telemetry5Min, TelemetryHour}

var (
	capSQL   = strconv.FormatInt(telemetry.Cap, 10)
	gaugeSQL = strconv.FormatInt(telemetry.GaugeMax, 10)
)

func telemetrySeriesColumns() []colSpec {
	cols := []colSpec{
		{"crawler_id", "uuid", true, ""},
		{"bucket_start", "timestamp with time zone", true, ""},
		{"counter_ms", "bigint", true, ""},
		{"reports", "bigint", true, ""},
		{"sessions_started", "bigint", true, ""},
		{"gap_reports", "bigint", true, ""},
		{"session_id", "uuid", true, ""},
		{"multi_session", "boolean", true, ""},
		{"saturated", "bigint", true, ""},
	}
	for _, c := range telemetry.Counters {
		cols = append(cols, colSpec{c.Key, "bigint", true, ""})
	}
	for _, g := range telemetry.Gauges {
		cols = append(cols, nullable(g.Key+"_min", "bigint"), nullable(g.Key+"_max", "bigint"),
			bigint(g.Key+"_sum"), bigint(g.Key+"_n"))
	}
	return cols
}

func telemetrySeriesChecks(table, unit string) []string {
	var aligned string
	switch unit {
	case "minute", "hour":
		aligned = fmt.Sprintf("date_trunc('%s', bucket_start, 'UTC') = bucket_start", unit)
	default: // 5 minutes
		aligned = "date_trunc('minute', bucket_start, 'UTC') = bucket_start AND (EXTRACT(minute FROM bucket_start AT TIME ZONE 'UTC'))::integer % 5 = 0"
	}
	checks := []string{fmt.Sprintf("CONSTRAINT %s_aligned CHECK (%s)", table, aligned)}
	ranged := []string{"counter_ms", "reports", "sessions_started", "gap_reports", "saturated"}
	for _, c := range telemetry.Counters {
		ranged = append(ranged, c.Key)
	}
	var parts []string
	for _, c := range ranged {
		parts = append(parts, c+" BETWEEN 0 AND "+capSQL)
	}
	checks = append(checks,
		fmt.Sprintf("CONSTRAINT %s_range CHECK (%s)", table, strings.Join(parts, " AND ")),
		fmt.Sprintf("CONSTRAINT %s_reports CHECK (reports >= 1)", table))
	for _, g := range telemetry.Gauges {
		n := g.Key
		// With samples, min and max are explicitly non-NULL: a NULL operand
		// would make the range test unknown, which a CHECK accepts.
		checks = append(checks, fmt.Sprintf(
			"CONSTRAINT %s_%s CHECK ((%s_n = 0 AND %s_sum = 0 AND %s_min IS NULL AND %s_max IS NULL) OR "+
				"(%s_n BETWEEN 1 AND %s AND %s_sum BETWEEN 0 AND %s AND %s_min IS NOT NULL AND %s_max IS NOT NULL AND "+
				"%s_min BETWEEN 0 AND %s_max AND %s_max <= %s))",
			table, n, n, n, n, n, n, capSQL, n, capSQL, n, n, n, n, n, gaugeSQL))
	}
	return checks
}

func telemetryStateTable() tableSpec {
	cols := []colSpec{
		{"crawler_id", "uuid", true, ""},
		nullable("last_received_at", "timestamp with time zone"),
		nullable("rate_window_start", "timestamp with time zone"),
		bigint("rate_window_reports"),
	}
	var parts []string
	parts = append(parts, "rate_window_reports BETWEEN 0 AND "+capSQL)
	for _, c := range TelemetryReceiptCounters {
		cols = append(cols, bigint(c))
		parts = append(parts, c+" BETWEEN 0 AND "+capSQL)
	}
	return tableSpec{name: TelemetryState, hot: true, pk: []string{"crawler_id"}, cols: cols,
		checks: []string{"CONSTRAINT " + TelemetryState + "_range CHECK (" + strings.Join(parts, " AND ") + ")"}}
}

// TelemetryReceiptCounters are the receipt diagnostics of
// crawler_telemetry_state (spec §5.4), in column order.
var TelemetryReceiptCounters = []string{
	"reports_stored", "reports_duplicate", "reports_stale", "reports_rebaselined", "reports_after_end",
	"reports_missing", "reports_refused_sessions", "reports_rate_limited", "counter_resets",
}

func telemetrySessionTable() tableSpec {
	cols := []colSpec{
		{"crawler_id", "uuid", true, ""},
		{"session_id", "uuid", true, ""},
		{"first_received_at", "timestamp with time zone", true, ""},
		{"last_received_at", "timestamp with time zone", true, ""},
		{"last_seq", "bigint", true, ""},
		{"last_uptime_ms", "bigint", true, ""},
		{"ended", "boolean", true, "false"},
		// The telemetry_interval_s of the session's last accepted report: its
		// own liveness horizon (spec §5.3).
		{"last_interval_s", "bigint", true, ""},
	}
	iv := telemetry.Config[telemetry.ConfigIndex("telemetry_interval_s")]
	parts := []string{"last_seq BETWEEN 1 AND " + capSQL, "last_uptime_ms BETWEEN 1 AND " + strconv.FormatInt(telemetry.MaxUptimeMs, 10),
		fmt.Sprintf("last_interval_s BETWEEN %d AND %d", iv.Min, iv.Max)}
	for _, c := range telemetry.Counters {
		cols = append(cols, colSpec{"c_" + c.Key, "bigint", true, ""})
		parts = append(parts, "c_"+c.Key+" BETWEEN 0 AND "+capSQL)
	}
	return tableSpec{name: TelemetrySession, hot: true, pk: []string{"crawler_id", "session_id"}, cols: cols,
		checks: []string{"CONSTRAINT " + TelemetrySession + "_range CHECK (" + strings.Join(parts, " AND ") + ")"}}
}

// TelemetryConfigColumn is the crawler_telemetry_latest column of a
// configuration key.
func TelemetryConfigColumn(key string) string { return "config_" + key }

func telemetryLatestTable() tableSpec {
	cols := []colSpec{
		{"crawler_id", "uuid", true, ""},
		{"last_report_at", "timestamp with time zone", true, ""},
		{"session_id", "uuid", true, ""},
		{"seq", "bigint", true, ""},
		{"session_started_at", "timestamp with time zone", true, ""},
		{"uptime_ms", "bigint", true, ""},
		{"clock_skew_ms", "bigint", true, ""},
		{"ended", "boolean", true, ""},
		{"build_version", "text", true, ""},
		{"build_commit", "text", true, ""},
		{"build_go", "text", true, ""},
		{"build_os", "text", true, ""},
		{"build_arch", "text", true, ""},
	}
	checks := []string{
		"CONSTRAINT " + TelemetryLatest + "_range CHECK (seq BETWEEN 1 AND " + capSQL + " AND uptime_ms BETWEEN 1 AND " +
			strconv.FormatInt(telemetry.MaxUptimeMs, 10) + ")",
		// The only signed integer: excluded from the 0..C rule.
		fmt.Sprintf("CONSTRAINT %s_clock_skew CHECK (clock_skew_ms BETWEEN %d AND %d)", TelemetryLatest, -telemetry.ClockSkewMax, telemetry.ClockSkewMax),
		"CONSTRAINT " + TelemetryLatest + "_build_version CHECK (build_version ~ '" + telemetry.BuildVersionPattern + "')",
		"CONSTRAINT " + TelemetryLatest + "_build_commit CHECK (build_commit ~ '" + telemetry.BuildCommitPattern + "')",
		"CONSTRAINT " + TelemetryLatest + "_build_go CHECK (build_go ~ '" + telemetry.BuildGoPattern + "')",
		"CONSTRAINT " + TelemetryLatest + "_build_os CHECK (build_os ~ '" + telemetry.BuildOSArchPattern + "')",
		"CONSTRAINT " + TelemetryLatest + "_build_arch CHECK (build_arch ~ '" + telemetry.BuildOSArchPattern + "')",
	}
	var cfg []string
	for _, c := range telemetry.Config {
		col := TelemetryConfigColumn(c.Key)
		switch c.Kind {
		case telemetry.ConfigBool:
			cols = append(cols, colSpec{col, "boolean", true, ""})
		case telemetry.ConfigLogLevel:
			cols = append(cols, colSpec{col, "smallint", true, ""})
			cfg = append(cfg, fmt.Sprintf("%s BETWEEN %d AND %d", col, c.Min, c.Max))
		default:
			cols = append(cols, colSpec{col, "bigint", true, ""})
			cfg = append(cfg, fmt.Sprintf("%s BETWEEN %d AND %d", col, c.Min, c.Max))
		}
	}
	checks = append(checks, "CONSTRAINT "+TelemetryLatest+"_config CHECK ("+strings.Join(cfg, " AND ")+")")
	var last []string
	for _, g := range telemetry.Gauges {
		cols = append(cols, nullable(g.Key+"_last", "bigint")) // NULL: not measured in the newest report
		last = append(last, fmt.Sprintf("(%s_last IS NULL OR %s_last BETWEEN 0 AND %s)", g.Key, g.Key, gaugeSQL))
	}
	checks = append(checks, "CONSTRAINT "+TelemetryLatest+"_gauges CHECK ("+strings.Join(last, " AND ")+")")
	return tableSpec{name: TelemetryLatest, hot: true, pk: []string{"crawler_id"}, cols: cols, checks: checks}
}

// telemetryTables lists the telemetry tables in creation order.
var telemetryTables = buildTelemetryTables()

func buildTelemetryTables() []tableSpec {
	var ts []tableSpec
	for i, unit := range []string{"minute", "5min", "hour"} {
		name := TelemetrySeriesTables[i]
		ts = append(ts, tableSpec{name: name, pk: []string{"crawler_id", "bucket_start"}, cols: telemetrySeriesColumns(),
			checks: telemetrySeriesChecks(name, unit)})
	}
	return append(ts, telemetryStateTable(), telemetrySessionTable(), telemetryLatestTable())
}
