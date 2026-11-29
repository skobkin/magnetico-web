package telemetry

import (
	"fmt"
	"strings"

	"github.com/skobkin/magnetico-web/internal/opstats"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
)

// The SQL of the report transaction, generated once from the inventory so
// that every stored sum uses the saturating form of spec §5.7.

const schema = opstats.SchemaName + "."

// sessionCounterColumns are the c_<key> columns of crawler_telemetry_session.
var sessionCounterColumns = func() []string {
	out := make([]string, wire.NumCounters)
	for i, c := range wire.Counters {
		out[i] = "c_" + c.Key
	}
	return out
}()

var selectSessionSQL = `SELECT last_seq, last_uptime_ms, ended, last_received_at, last_interval_s, ` + strings.Join(sessionCounterColumns, ", ") +
	` FROM ` + schema + opstats.TelemetrySession + ` WHERE crawler_id = $1 AND session_id = $2 FOR UPDATE`

// selectStateSQL locks the crawler's state row and reads the receipt time
// GREATEST(clock, last_received_at + 1 µs) (spec §5.1), the database clock
// itself for the rate window (§3.3), and the window. $1 crawler; $2 is NULL
// (the clock is clock_timestamp()) except in tests.
var selectStateSQL = `SELECT GREATEST(COALESCE($2::timestamptz, clock_timestamp()), last_received_at + interval '1 microsecond'),
COALESCE($2::timestamptz, clock_timestamp()), rate_window_start, rate_window_reports
FROM ` + schema + opstats.TelemetryState + ` WHERE crawler_id = $1 FOR UPDATE`

// countSessionsSQL counts, for $1 crawler at receipt time $2, the live
// session rows, each by its own gap limit max(5 × last_interval_s, 15 min)
// (gapMsOf), and all retained rows (spec §5.3).
var countSessionsSQL = `SELECT count(*) FILTER (WHERE NOT ended AND last_received_at >= $2::timestamptz - GREATEST(5 * last_interval_s, 900) * interval '1 second'), count(*)
FROM ` + schema + opstats.TelemetrySession + ` WHERE crawler_id = $1`

// insertSessionSQL: $1 crawler, $2 session, $3 received_at, $4 seq, $5 uptime,
// $6 ended, $7 telemetry_interval_s, $8.. counters.
var insertSessionSQL = func() string {
	ph := make([]string, wire.NumCounters)
	for i := range ph {
		ph[i] = fmt.Sprintf("$%d", i+8)
	}
	return `INSERT INTO ` + schema + opstats.TelemetrySession + ` (crawler_id, session_id, first_received_at, last_received_at, last_seq, last_uptime_ms, ended, last_interval_s, ` +
		strings.Join(sessionCounterColumns, ", ") + `) VALUES ($1, $2, $3, $3, $4, $5, $6, $7, ` + strings.Join(ph, ", ") + `)`
}()

// updateSessionSQL: same parameters as insertSessionSQL.
var updateSessionSQL = func() string {
	set := make([]string, wire.NumCounters)
	for i, c := range sessionCounterColumns {
		set[i] = fmt.Sprintf("%s = $%d", c, i+8)
	}
	return `UPDATE ` + schema + opstats.TelemetrySession + ` SET last_received_at = $3, last_seq = $4, last_uptime_ms = $5, ended = ended OR $6, last_interval_s = $7, ` +
		strings.Join(set, ", ") + ` WHERE crawler_id = $1 AND session_id = $2`
}()

// upsertSeriesSQL renders the upsert of one time-series table. Parameters:
// $1 crawler, $2 bucket_start, $3 counter_ms, $4 sessions_started,
// $5 gap_reports, $6 session_id, then the counters, then per gauge
// min, max, sum, n.
func upsertSeriesSQL(table string) string {
	cols := []string{"crawler_id", "bucket_start", "counter_ms", "reports", "sessions_started", "gap_reports", "session_id", "multi_session", "saturated"}
	vals := []string{"$1", "$2", "$3", "1", "$4", "$5", "$6", "false", "0"}
	n := 7
	add := []string{"counter_ms", "reports", "sessions_started", "gap_reports"}
	for _, c := range wire.Counters {
		cols = append(cols, c.Key)
		vals = append(vals, fmt.Sprintf("$%d", n))
		add = append(add, c.Key)
		n++
	}
	var gaugeSet []string
	for _, g := range wire.Gauges {
		k := g.Key
		cols = append(cols, k+"_min", k+"_max", k+"_sum", k+"_n")
		vals = append(vals, fmt.Sprintf("$%d", n), fmt.Sprintf("$%d", n+1), fmt.Sprintf("$%d", n+2), fmt.Sprintf("$%d", n+3))
		n += 4
		add = append(add, k+"_sum", k+"_n")
		gaugeSet = append(gaugeSet,
			fmt.Sprintf("%s_min = LEAST(t.%s_min, EXCLUDED.%s_min)", k, k, k),
			fmt.Sprintf("%s_max = GREATEST(t.%s_max, EXCLUDED.%s_max)", k, k, k))
	}
	set := []string{"multi_session = t.multi_session OR t.session_id <> EXCLUDED.session_id"}
	var sat []string
	for _, c := range add {
		set = append(set, c+" = "+wire.SatAddSQL("t."+c, "EXCLUDED."+c))
		sat = append(sat, wire.SaturatesSQL("t."+c, "EXCLUDED."+c))
	}
	set = append(set, "saturated = "+wire.SatAddSQL("t.saturated", "("+strings.Join(sat, " + ")+")"))
	set = append(set, gaugeSet...)
	return `INSERT INTO ` + schema + table + ` AS t (` + strings.Join(cols, ", ") + `) VALUES (` + strings.Join(vals, ", ") +
		`) ON CONFLICT (crawler_id, bucket_start) DO UPDATE SET ` + strings.Join(set, ", ")
}

var upsertSeries = func() map[string]string {
	m := map[string]string{}
	for _, t := range opstats.TelemetrySeriesTables {
		m[t] = upsertSeriesSQL(t)
	}
	return m
}()

// upsertLatestSQL: $1 crawler, $2 last_report_at, $3 session, $4 seq,
// $5 session_started_at, $6 uptime, $7 clock skew, $8 ended, $9..$13 build,
// then the configuration, then the gauges' last values.
var upsertLatestSQL = func() string {
	cols := []string{"crawler_id", "last_report_at", "session_id", "seq", "session_started_at", "uptime_ms", "clock_skew_ms", "ended",
		"build_version", "build_commit", "build_go", "build_os", "build_arch"}
	for _, c := range wire.Config {
		cols = append(cols, opstats.TelemetryConfigColumn(c.Key))
	}
	for _, g := range wire.Gauges {
		cols = append(cols, g.Key+"_last")
	}
	ph := make([]string, len(cols))
	var set []string
	for i, c := range cols {
		ph[i] = fmt.Sprintf("$%d", i+1)
		if i > 0 {
			set = append(set, c+" = EXCLUDED."+c)
		}
	}
	return `INSERT INTO ` + schema + opstats.TelemetryLatest + ` (` + strings.Join(cols, ", ") + `) VALUES (` + strings.Join(ph, ", ") +
		`) ON CONFLICT (crawler_id) DO UPDATE SET ` + strings.Join(set, ", ")
}()

// updateStateSQL: $1 crawler, $2 last_received_at, $3 rate_window_start,
// $4 rate_window_reports, then one increment per receipt counter.
var updateStateSQL = func() string {
	set := []string{"last_received_at = $2", "rate_window_start = $3", "rate_window_reports = $4"}
	for i, c := range opstats.TelemetryReceiptCounters {
		set = append(set, c+" = "+wire.SatAddSQL(c, fmt.Sprintf("$%d::bigint", i+5)))
	}
	return `UPDATE ` + schema + opstats.TelemetryState + ` SET ` + strings.Join(set, ", ") + ` WHERE crawler_id = $1`
}()
