package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/ingest/stats"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/telemetry"
)

func counterColumnList() string {
	keys := make([]string, telemetry.NumCounters)
	for i, c := range telemetry.Counters {
		keys[i] = c.Key
	}
	return strings.Join(keys, ",")
}

// A report through the real service is stored in the crawler's telemetry,
// identified by the credential, and changes no ingest statistics counter
// except the authenticator's (U12).
func TestTelemetryThroughTheService(t *testing.T) {
	dsn := prepareDBWithStats(t)
	r := startService(t, dsn, func(o *Options) { o.statsWriter = fastStats })
	st, b, err := r.post("/telemetry", string(telemetryBody(t, nil)))
	if err != nil || st != http.StatusAccepted || !strings.Contains(string(b), `"stored"`) {
		t.Fatalf("%v %d %s", err, st, b)
	}
	if countRows(t, dsn, `SELECT count(*) FROM magnetico_stats.crawler_telemetry_latest l JOIN magnetico_ingest.crawlers c ON c.crawler_id = l.crawler_id`) != 1 ||
		countRows(t, dsn, `SELECT count(*) FROM magnetico_stats.crawler_telemetry_minute`) != 1 {
		t.Fatal("the report was not stored for the authenticated crawler")
	}
	eventually(t, "a statistics flush", func() bool {
		return countRows(t, dsn, `SELECT COALESCE(sum(auth_db_lookups), 0) FROM magnetico_stats.agg_hour`) == 1
	})
	for _, col := range []string{"submit_requests", "exists_requests", "records_received", "bytes_body", "rejected_malformed", "rejected_internal"} {
		if got := countRows(t, dsn, `SELECT COALESCE(sum(`+col+`), 0) FROM magnetico_stats.agg_hour`); got != 0 {
			t.Errorf("%s = %d after a telemetry request", col, got)
		}
	}
	if countRows(t, dsn, `SELECT count(*) FROM magnetico_stats.crawler_activity`) != 0 {
		t.Error("telemetry updated crawler_activity (U10)")
	}
}

// The kill switch disables telemetry with the statistics: no telemetry
// connection, 503 telemetry_unavailable.
func TestTelemetryKillSwitch(t *testing.T) {
	dsn := prepareDBWithStats(t)
	r := startService(t, dsn, func(o *Options) { o.StatsDisabled = true })
	st, b, err := r.post("/telemetry", string(telemetryBody(t, nil)))
	if err != nil || st != http.StatusServiceUnavailable || errCode(t, b) != "telemetry_unavailable" {
		t.Fatalf("%v %d %s", err, st, b)
	}
	if n := countRows(t, dsn, `SELECT count(*) FROM pg_stat_activity WHERE application_name LIKE 'magnetico-telemetry%' AND datname = current_database()`); n != 0 {
		t.Fatalf("%d telemetry connections with the kill switch on", n)
	}
}

func TestTelemetryHousekeepingRunsInTheService(t *testing.T) {
	dsn := prepareDBWithStats(t)
	cols := "crawler_id, bucket_start, counter_ms, reports, sessions_started, gap_reports, session_id, multi_session, saturated"
	var zeros []string
	var counters []string
	for _, c := range strings.Split(counterColumnList(), ",") {
		counters = append(counters, c)
		zeros = append(zeros, "0")
	}
	pool := mustPool(t, dsn)
	defer pool.Close()
	if _, err := pool.Exec(t.Context(), `INSERT INTO magnetico_stats.crawler_telemetry_minute (`+cols+`, `+strings.Join(counters, ", ")+`)
VALUES (gen_random_uuid(), '2020-01-01T00:00:00Z', 1, 1, 0, 0, gen_random_uuid(), false, 0, `+strings.Join(zeros, ", ")+`)`); err != nil {
		t.Fatal(err)
	}
	pool.Close()
	startService(t, dsn, func(o *Options) { o.telemetryHousekeeping = 100 * time.Millisecond })
	eventually(t, "the expired minute row to be pruned", func() bool {
		return countRows(t, dsn, `SELECT count(*) FROM magnetico_stats.crawler_telemetry_minute`) == 0
	})
}

// Telemetry housekeeping is stopped together with the consumer and the HTTP
// server, not after them, and must be done within the handlers' budget
// (review of #72): a housekeeping loop that takes 400 ms to return after its
// cancellation does not lengthen a shutdown that waits on a stalled record.
func TestShutdownStopsHousekeepingConcurrently(t *testing.T) {
	dsn := prepareDBWithStats(t)
	var st *stallStore
	var begin time.Time
	cancelled := make(chan struct{})
	returned := make(chan struct{})
	r := startService(t, dsn, func(o *Options) {
		shutdownOptions(&st, true)(o)
		// The record stays stalled until the test releases it, so whatever is
		// observed before that happened while the consumer was still running.
		o.ConsumerGrace = time.Hour
		o.housekeepingRun = func(ctx context.Context, _ func(context.Context)) {
			<-ctx.Done()
			close(cancelled)
			time.Sleep(400 * time.Millisecond)
			close(returned)
		}
	})
	t.Cleanup(func() { st.unblock() }) // runs before the service's cleanup
	if code, b, err := r.post("/torrents", records(recJSON(t, 1))); err != nil || code != 202 {
		t.Fatalf("submit: %v %d %s", err, code, b)
	}
	waitEntered(t, st)
	begin = time.Now()
	r.cancel()
	for what, ch := range map[string]chan struct{}{"cancelled": cancelled, "finished": returned} {
		select {
		case <-ch:
		case <-time.After(30 * time.Second):
			t.Fatalf("housekeeping was not %s while the consumer was still on its record", what)
		}
	}
	st.unblock()
	err, ok := r.wait(15 * time.Second)
	took := time.Since(begin)
	if !ok || err != nil {
		t.Fatalf("Run = %v (returned %v), want a clean shutdown", err, ok)
	}
	t.Logf("shutdown with a stalled record and slow housekeeping took %v", took.Round(time.Millisecond))
}

// Housekeeping that ignores its cancellation is abandoned at the end of the
// handlers' budget: Run reports ErrShutdownIncomplete without waiting a
// further grace for it.
func TestShutdownAbandonsStuckHousekeeping(t *testing.T) {
	dsn := prepareDBWithStats(t)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	r := startService(t, dsn, func(o *Options) {
		o.HTTPGrace = time.Second
		o.HandlerGrace = time.Second
		o.housekeepingRun = func(context.Context, func(context.Context)) { <-release }
		o.statsWriter = func(w *stats.WriterOptions) { w.QueueInterval = time.Hour }
	})
	// The abandoned instance keeps its pools: a connection still being dialled
	// when Run returns would appear after the waiver below. The first heartbeat
	// comes after the writer's other start-up connection.
	eventually(t, "the first heartbeat", func() bool {
		return countRows(t, dsn, `SELECT count(*) FROM magnetico_stats.snapshot`) == 1
	})
	begin := time.Now()
	r.cancel()
	err, ok := r.wait(15 * time.Second)
	took := time.Since(begin)
	if !ok || !errors.Is(err, ErrShutdownIncomplete) {
		t.Fatalf("Run = %v (returned %v), want ErrShutdownIncomplete", err, ok)
	}
	if took > 1800*time.Millisecond {
		t.Errorf("shutdown took %v, want about HandlerGrace (1 s)", took)
	}
	t.Logf("abandoned instance: %d connections left open by design", pgtest.AllowConnectionsOpenNow(t, dsn))
}
