//go:build loadtest

package telemetry

// Task 11 qualification C6 (storage against the estimate of spec §6.6) and C7
// (bounded, isolated housekeeping). Not part of the ordinary suite.
//
//	MAGNETICO_TELEMETRY_OUT   directory for the JSON lines (created)

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/opstats"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
)

func qualifyOut(t *testing.T, name string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	t.Logf("%s %s", name, b)
	dir := os.Getenv("MAGNETICO_TELEMETRY_OUT")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// fillSeries inserts n realistic rows for crawler into a series table at
// step intervals ending before end: every counter a non-zero delta, every
// gauge measured.
func (e *tenv) fillSeries(table, crawler string, n int, step string, end time.Time) {
	e.t.Helper()
	cols := []string{"crawler_id", "bucket_start", "counter_ms", "reports", "sessions_started", "gap_reports", "session_id", "multi_session", "saturated"}
	vals := []string{"$1", "$2::timestamptz - (g * $3::interval)", "60000 + (g % 7)", "1", "0", "0", "'00000000-0000-4000-8000-0000000000ee'", "false", "0"}
	for i, c := range wire.Counters {
		cols = append(cols, c.Key)
		vals = append(vals, fmt.Sprintf("(g * %d) %% 1000003", 37+i))
	}
	for i, g := range wire.Gauges {
		cols = append(cols, g.Key+"_min", g.Key+"_max", g.Key+"_sum", g.Key+"_n")
		vals = append(vals, fmt.Sprintf("(g %% %d)", 11+i), fmt.Sprintf("(g %% %d) + 1000", 11+i), fmt.Sprintf("((g %% %d) + 500) * 60", 11+i), "60")
	}
	e.exec(`INSERT INTO magnetico_stats.`+table+` (`+strings.Join(cols, ", ")+`) SELECT `+strings.Join(vals, ", ")+
		` FROM generate_series(1, $4) g`, crawler, end, step, n)
}

func TestQualifyC6Storage(t *testing.T) {
	e := newTEnv(t)
	end := time.Now().UTC().Truncate(time.Hour)
	e.fillSeries(opstats.TelemetryMinute, crawlerA, 30*1440, "1 minute", end)
	e.fillSeries(opstats.Telemetry5Min, crawlerA, 365*288, "5 minutes", end)
	e.fillSeries(opstats.TelemetryHour, crawlerA, 365*24, "1 hour", end)
	e.exec(`VACUUM ANALYZE magnetico_stats.crawler_telemetry_minute`)
	e.exec(`VACUUM ANALYZE magnetico_stats.crawler_telemetry_5min`)
	e.exec(`VACUUM ANALYZE magnetico_stats.crawler_telemetry_hour`)
	res := map[string]any{"estimate_mib": map[string]float64{"minute_30d": 46, "5min_365d": 110, "hour_1y": 9}}
	for _, tbl := range opstats.TelemetrySeriesTables {
		var rows, total, heap int64
		var width float64
		if err := e.pool.QueryRow(bg, `SELECT count(*), pg_total_relation_size('magnetico_stats.`+tbl+`'), pg_relation_size('magnetico_stats.`+tbl+`'),
avg(pg_column_size(t.*)) FROM magnetico_stats.`+tbl+` t`).Scan(&rows, &total, &heap, &width); err != nil {
			t.Fatal(err)
		}
		res[tbl] = map[string]any{"rows": rows, "total_mib": float64(total) / (1 << 20), "heap_mib": float64(heap) / (1 << 20), "avg_row_bytes": width}
	}
	qualifyOut(t, "c6", res)
}

// C7: a one-day backlog for 10 crawlers on top of 30 days of live minute
// rows, pruned in passes under the 10 s deadline while the statistics tables
// are locked and report transactions hold rows.
func TestQualifyC7Housekeeping(t *testing.T) {
	e := newTEnv(t)
	end := time.Now().UTC().Truncate(time.Hour)
	for i := range 10 {
		c := fmt.Sprintf("00000000-0000-4000-8000-0000000007%02d", i)
		e.fillSeries(opstats.TelemetryMinute, c, 31*1440, "1 minute", end) // the last day is expired
	}
	e.exec(`VACUUM ANALYZE magnetico_stats.crawler_telemetry_minute`)
	expired := e.int(`SELECT count(*) FROM magnetico_stats.crawler_telemetry_minute WHERE bucket_start < now() - interval '30 days'`)
	var plan []string
	rows, err := e.pool.Query(bg, `EXPLAIN `+pruneSQL(pruneTargets[0]))
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var l string
		_ = rows.Scan(&l)
		plan = append(plan, l)
	}
	rows.Close()
	ctx, cancel := context.WithTimeout(bg, 10*time.Minute)
	defer cancel()
	stats, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range opstats.GroupTableNames(opstats.GroupStatistics) {
		if _, err := stats.Exec(ctx, `LOCK TABLE magnetico_stats.`+n+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
	}
	report, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var held int64
	if err := report.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM magnetico_stats.crawler_telemetry_minute WHERE bucket_start < now() - interval '30 days'
ORDER BY bucket_start LIMIT 50 FOR UPDATE) s`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	var passes []map[string]any
	for i := 0; i < 20; i++ {
		start := time.Now()
		r, err := e.s.Prune(ctx)
		if err != nil {
			t.Fatal(err)
		}
		passes = append(passes, map[string]any{"seconds": time.Since(start).Seconds(), "deleted": r.Deleted["crawler_telemetry_minute"], "batches": r.Batches, "deadline": r.Deadline})
		if r.Deleted["crawler_telemetry_minute"] == 0 {
			break
		}
	}
	_ = report.Rollback(ctx)
	_ = stats.Rollback(ctx)
	left := e.int(`SELECT count(*) FROM magnetico_stats.crawler_telemetry_minute WHERE bucket_start < now() - interval '30 days'`)
	qualifyOut(t, "c7", map[string]any{"live_rows": e.count("crawler_telemetry_minute"), "expired_rows": expired, "held_by_reports": held,
		"passes": passes, "expired_left_after_passes": left, "explain": plan})
	if left != held {
		t.Errorf("%d expired rows left, want only the %d held by report transactions", left, held)
	}
}
