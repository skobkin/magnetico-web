package telemetry

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/advisory"
	"github.com/skobkin/magnetico-web/internal/opstats"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
)

// oldRows inserts n minimal rows into a series table at bucket starts going
// back from `from` (one minute apart, so they stay aligned at every unit
// when spaced by the table's resolution).
func (e *tenv) oldRows(table string, n int, from string, step string) {
	e.t.Helper()
	cols := "crawler_id, bucket_start, counter_ms, reports, sessions_started, gap_reports, session_id, multi_session, saturated, " +
		strings.Join(counterKeys(), ", ")
	e.exec(`INSERT INTO magnetico_stats.`+table+` (`+cols+`)
SELECT gen_random_uuid(), $1::timestamptz - (g * $2::interval), 1, 1, 0, 0, gen_random_uuid(), false, 0, `+zeroList()+`
FROM generate_series(0, $3 - 1) g`, from, step, n)
}

func counterKeys() []string {
	out := make([]string, wire.NumCounters)
	for i, c := range wire.Counters {
		out[i] = c.Key
	}
	return out
}

func (e *tenv) count(table string) int64 {
	return e.int(`SELECT count(*) FROM magnetico_stats.` + table)
}

func TestPruneRetentionAndKeptTables(t *testing.T) {
	e := newTEnv(t)
	e.oldRows("crawler_telemetry_minute", 5, "2020-01-01T00:00:00Z", "1 minute")
	e.oldRows("crawler_telemetry_minute", 3, time.Now().UTC().Truncate(time.Minute).Add(-29*24*time.Hour).Format(time.RFC3339), "1 minute")
	e.oldRows("crawler_telemetry_5min", 4, "2020-01-01T00:00:00Z", "5 minutes")
	e.oldRows("crawler_telemetry_5min", 2, time.Now().UTC().Truncate(time.Hour).Add(-300*24*time.Hour).Format(time.RFC3339), "5 minutes")
	e.oldRows("crawler_telemetry_hour", 6, "2020-01-01T00:00:00Z", "1 hour")
	s := wire.NewSessionID()
	e.mustSubmit(crawlerA, rep(s, 1, 1000, 1), Stored)
	e.exec(`UPDATE magnetico_stats.crawler_telemetry_latest SET last_report_at = '2020-01-01T00:00:00Z'`)
	old := wire.NewSessionID()
	e.mustSubmit("00000000-0000-4000-8000-0000000000c1", rep(old, 1, 1000, 1), Stored)
	e.exec(`UPDATE magnetico_stats.crawler_telemetry_session SET last_received_at = now() - interval '49 hours' WHERE session_id = $1`, old.String())
	keep := wire.NewSessionID()
	e.mustSubmit("00000000-0000-4000-8000-0000000000c2", rep(keep, 1, 1000, 1), Stored)
	e.exec(`UPDATE magnetico_stats.crawler_telemetry_session SET last_received_at = now() - interval '47 hours' WHERE session_id = $1`, keep.String())

	res, err := e.s.Prune(bg)
	if err != nil || res.Yielded || res.Deadline {
		t.Fatalf("%+v %v", res, err)
	}
	if res.Deleted["crawler_telemetry_minute"] != 5 || res.Deleted["crawler_telemetry_5min"] != 4 || res.Deleted["crawler_telemetry_session"] != 1 {
		t.Fatalf("deleted %v", res.Deleted)
	}
	// Hourly, state and latest rows are never pruned; recent rows are kept.
	if e.count("crawler_telemetry_hour") != 6+3 || e.count("crawler_telemetry_latest") != 3 || e.count("crawler_telemetry_state") != 3 {
		t.Fatal("a kept table lost rows")
	}
	if e.count("crawler_telemetry_minute") != 3+3 || e.count("crawler_telemetry_5min") != 2+3 || e.count("crawler_telemetry_session") != 2 {
		t.Fatal("recent rows were pruned")
	}
	if e.int(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`) != 0 {
		t.Fatal("an advisory lock outlived its batch")
	}
}

func TestPruneBacklogContinuesAtTheNextPass(t *testing.T) {
	e := newTEnv(t)
	e.oldRows("crawler_telemetry_minute", MaxBatches*BatchRows+1500, "2020-06-01T00:00:00Z", "1 minute")
	res, err := e.s.Prune(bg)
	if err != nil || res.Deleted["crawler_telemetry_minute"] != int64(MaxBatches*BatchRows) || res.Batches < MaxBatches {
		t.Fatalf("first pass %+v %v", res, err)
	}
	res, err = e.s.Prune(bg)
	if err != nil || res.Deleted["crawler_telemetry_minute"] != 1500 {
		t.Fatalf("second pass %+v %v", res, err)
	}
	if e.count("crawler_telemetry_minute") != 0 {
		t.Fatal("backlog left")
	}
}

// Housekeeping is isolated: the statistics tables locked do not stop it, a
// row a report transaction holds is skipped, and while another instance
// holds the try-lock no batch runs.
func TestPruneIsolation(t *testing.T) {
	e := newTEnv(t)
	e.oldRows("crawler_telemetry_minute", 10, "2020-01-01T00:00:00Z", "1 minute")
	ctx, cancel := context.WithTimeout(bg, 30*time.Second)
	defer cancel()

	// The statistics flush blocked: every statistics table locked.
	stats, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range opstats.GroupTableNames(opstats.GroupStatistics) {
		if _, err := stats.Exec(ctx, `LOCK TABLE magnetico_stats.`+n+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
	}
	// A report transaction holding one of the old rows.
	report, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var held string
	if err := report.QueryRow(ctx, `SELECT crawler_id::text FROM magnetico_stats.crawler_telemetry_minute ORDER BY bucket_start LIMIT 1 FOR UPDATE`).Scan(&held); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := e.s.Prune(ctx)
	if err != nil || res.Deleted["crawler_telemetry_minute"] != 9 || time.Since(start) > 5*time.Second {
		t.Fatalf("with the statistics locked and a held row: %+v %v in %v", res, err, time.Since(start))
	}
	_ = report.Rollback(ctx)
	_ = stats.Rollback(ctx)

	// A flush with housekeeping blocked (the telemetry tables locked) completes.
	tel, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range opstats.GroupTableNames(opstats.GroupTelemetry) {
		if _, err := tel.Exec(ctx, `LOCK TABLE magnetico_stats.`+n+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO magnetico_stats.agg_hour (bucket_start, records_received) VALUES ('2026-01-01T10:00:00Z', 1)
ON CONFLICT (bucket_start) DO UPDATE SET records_received = magnetico_stats.agg_hour.records_received + 1`); err != nil {
		t.Fatalf("a statistics write with the telemetry tables locked: %v", err)
	}
	_ = tel.Rollback(ctx)

	// Another instance holds the lock: the pass yields without a batch.
	other, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisory.TelemetryHousekeeping); err != nil {
		t.Fatal(err)
	}
	res, err = e.s.Prune(ctx)
	if err != nil || !res.Yielded || res.Batches != 0 {
		t.Fatalf("with the lock held elsewhere: %+v %v", res, err)
	}
	// Released at that instance's COMMIT.
	if err := other.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err = e.s.Prune(ctx); err != nil || res.Yielded || res.Deleted["crawler_telemetry_minute"] != 1 {
		t.Fatalf("after the COMMIT: %+v %v", res, err)
	}
}

// The transaction-scoped lock is released by ROLLBACK and by a lost
// connection: nothing lingers.
func TestPruneLockReleasedOnRollbackAndConnectionLoss(t *testing.T) {
	e := newTEnv(t)
	e.oldRows("crawler_telemetry_minute", 3, "2020-01-01T00:00:00Z", "1 minute")
	ctx := bg
	// ROLLBACK.
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisory.TelemetryHousekeeping); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(ctx)
	if res, err := e.s.Prune(ctx); err != nil || res.Yielded {
		t.Fatalf("after a ROLLBACK: %+v %v", res, err)
	}
	// Connection loss: the holder's backend is terminated mid-transaction.
	e.oldRows("crawler_telemetry_minute", 3, "2020-02-01T00:00:00Z", "1 minute")
	conn, err := pgx.Connect(ctx, e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var pid int
	if err := conn.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `BEGIN`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisory.TelemetryHousekeeping); err != nil {
		t.Fatal(err)
	}
	if res, err := e.s.Prune(ctx); err != nil || !res.Yielded {
		t.Fatalf("while held: %+v %v", res, err)
	}
	e.exec(`SELECT pg_terminate_backend($1)`, pid)
	deadline := time.Now().Add(5 * time.Second)
	for e.int(`SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if res, err := e.s.Prune(ctx); err != nil || res.Yielded || res.Deleted["crawler_telemetry_minute"] != 3 {
		t.Fatalf("after the connection loss: %+v %v", res, err)
	}
}

// Two instances pruning concurrently never run batches at the same time.
func TestTwoInstancesNeverRunBatchesAtOnce(t *testing.T) {
	e := newTEnv(t)
	e.oldRows("crawler_telemetry_minute", 6000, "2020-01-01T00:00:00Z", "1 minute")
	a, b := e.s, newStore(t, e.dsn)
	var wg sync.WaitGroup
	results := make([]PruneResult, 2)
	for i, s := range []*Store{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				r, err := s.Prune(bg)
				if err != nil {
					t.Error(err)
					return
				}
				results[i].Deleted = mergeDeleted(results[i].Deleted, r.Deleted)
				if !r.Yielded {
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()
	total := results[0].Deleted["crawler_telemetry_minute"] + results[1].Deleted["crawler_telemetry_minute"]
	if total != 6000 || e.count("crawler_telemetry_minute") != 0 {
		t.Fatalf("deleted %d in total", total)
	}
}

func mergeDeleted(a, b map[string]int64) map[string]int64 {
	if a == nil {
		a = map[string]int64{}
	}
	for k, v := range b {
		a[k] += v
	}
	return a
}

// Deduplication horizon (spec §5.3): within 48 h of the session's last
// advancing report every duplicate or stale delivery is a no-op, also after
// an ingest restart (a new store); after the row is pruned a lone replayed
// seq > 1 report is rebaselined, and a replay of consecutive old reports is
// counted again (the documented limit).
func TestDeduplicationHorizon(t *testing.T) {
	e := newTEnv(t)
	s := wire.NewSessionID()
	reports := []*wire.Report{rep(s, 1, 30_000, 10), rep(s, 2, 90_000, 20), rep(s, 3, 150_000, 30)}
	for _, r := range reports {
		e.mustSubmit(crawlerA, r, Stored)
	}
	total := counterSum(e, "crawler_telemetry_hour", crawlerA)
	// 47 h later, after an ingest restart: still deduplicated.
	e.exec(`UPDATE magnetico_stats.crawler_telemetry_session SET last_received_at = now() - interval '47 hours'`)
	if _, err := e.s.Prune(bg); err != nil {
		t.Fatal(err)
	}
	restarted := newStore(t, e.dsn)
	for i, r := range reports {
		got, err := restarted.Submit(bg, crawlerA, r)
		want := Stale
		if i == 2 {
			want = Duplicate
		}
		if err != nil || got != want {
			t.Fatalf("replay %d within 48 h: %q %v", i, got, err)
		}
	}
	if counterSum(e, "crawler_telemetry_hour", crawlerA) != total {
		t.Fatal("a replay within the horizon changed the series")
	}
	// 49 h: pruned.
	e.exec(`UPDATE magnetico_stats.crawler_telemetry_session SET last_received_at = now() - interval '49 hours'`)
	if res, err := e.s.Prune(bg); err != nil || res.Deleted["crawler_telemetry_session"] != 1 {
		t.Fatalf("prune: %+v %v", res, err)
	}
	// A lone replayed seq > 1 report: rebaselined, stores nothing itself.
	e.mustSubmit(crawlerA, reports[1], Rebaselined)
	if counterSum(e, "crawler_telemetry_hour", crawlerA) != total {
		t.Fatal("the lone replay stored a delta")
	}
	// The documented limit: the next consecutive old report is counted again.
	e.mustSubmit(crawlerA, reports[2], Stored)
	if got := counterSum(e, "crawler_telemetry_hour", crawlerA); got != total+10 {
		t.Fatalf("total %d: the stated limit is that consecutive replays after pruning are counted again (want %d)", got, total+10)
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := NewLimiter(func() time.Time { return now })
	for i := range LimiterBurst {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatalf("token %d refused", i)
		}
	}
	ok, wait := l.Allow("a")
	if ok || wait != 4 { // 16 per minute: one token every 3.75 s
		t.Fatalf("empty bucket: %v %d", ok, wait)
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("another crawler is limited")
	}
	now = now.Add(4 * time.Second)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("no refill")
	}
	// The map is bounded; the least recently used bucket is evicted.
	for i := range LimiterEntries + 10 {
		l.Allow("c" + strings.Repeat("x", i%3) + string(rune('A'+i%26)) + time.Duration(i).String())
	}
	if n := l.lru.Len(); n != LimiterEntries || len(l.entries) != LimiterEntries {
		t.Fatalf("%d buckets, %d map entries", n, len(l.entries))
	}
}
