//go:build loadtest

package cli

// Task 11 qualification (docs/wip/11-crawler-telemetry-plan.md, C2 and C4),
// with the real binaries on synthetic data. Not part of the ordinary suite.
//
//	MAGNETICO_TELEMETRY_OUT       directory for the JSON lines (created)
//	MAGNETICO_TELEMETRY_C4        duration of the 50-crawler phase (default 3m)
//	MAGNETICO_TELEMETRY_C2        duration of each ingestion condition (default 2m)
//
// C4: 50 simulated crawlers report every 15 s through 2 ingest instances; the
// HTTP latency of a report (which contains its transaction) is recorded, the
// connections of each instance are sampled by application name, and a burst
// shows the two telemetry slots. C2: one ingest admits 200 records/s while 4
// crawlers report every 15 s, with the telemetry tables unlocked and then
// locked ACCESS EXCLUSIVE, against a control without reporters; admission
// latency, throughput, refusals and the statistics flush are recorded.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/codec"
	"github.com/skobkin/magnetico-web/internal/ingest/record"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/persistence"
)

func qualifyDuration(env string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(env)); err == nil && d > 0 {
		return d
	}
	return def
}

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

// latencies collects durations safely.
type latencies struct {
	mu sync.Mutex
	v  []float64
}

func (l *latencies) add(d time.Duration) {
	l.mu.Lock()
	l.v = append(l.v, float64(d.Microseconds())/1000)
	l.mu.Unlock()
}

func (l *latencies) pct(p float64) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.v) == 0 {
		return 0
	}
	s := slices.Clone(l.v)
	slices.Sort(s)
	return s[min(len(s)-1, int(p*float64(len(s))))]
}

// simCrawler is one simulated crawler process: one session, increasing
// cumulative counters, one report per interval.
type simCrawler struct {
	token string
	sess  telemetry.SessionID
	seq   int64
	start time.Time
	last  time.Time
}

func (c *simCrawler) report(interval time.Duration) []byte {
	now := time.Now()
	c.seq++
	up := max(now.Sub(c.start).Milliseconds(), 1)
	iv := up
	if c.seq > 1 {
		iv = min(max(now.Sub(c.last).Milliseconds(), 1), up)
	}
	c.last = now
	r := &telemetry.Report{V: 1, SessionID: c.sess, Seq: c.seq, UptimeMs: up, IntervalMs: iv, SentAt: now.UnixMilli(),
		Build: telemetry.Build{Version: "0.8.0", Commit: "unknown", Go: "go1.27.4", OS: "linux", Arch: "amd64"}}
	for i, k := range telemetry.Config {
		r.Config[i] = k.Min
	}
	r.Config[telemetry.ConfigIndex("telemetry_interval_s")] = int64(interval / time.Second)
	for i := range r.Counters {
		r.Counters[i] = c.seq * int64(100+i)
	}
	for i, g := range telemetry.Gauges {
		r.Gauges[i] = telemetry.Gauge{Present: true, Last: 7, Min: 7, Max: 7, Sum: 7, N: 1}
		if g.Sampling == telemetry.Hz1 && iv >= 1000 {
			n := min(iv/1000, telemetry.MaxSamples)
			r.Gauges[i] = telemetry.Gauge{Present: true, Last: 5, Min: 1, Max: 9, Sum: 5 * n, N: n}
		}
	}
	b, _ := r.MarshalJSON()
	return b
}

type telemetryLoad struct {
	lat      latencies
	statuses sync.Map // int → *atomic.Int64
	hc       *http.Client
}

func (l *telemetryLoad) count(code int) {
	v, _ := l.statuses.LoadOrStore(code, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
}

func (l *telemetryLoad) codes() map[string]int64 {
	out := map[string]int64{}
	l.statuses.Range(func(k, v any) bool { out[strconv.Itoa(k.(int))] = v.(*atomic.Int64).Load(); return true })
	return out
}

func (l *telemetryLoad) send(addr, token string, body []byte) int {
	req, _ := http.NewRequest("POST", "http://"+addr+"/api/ingest/v1/telemetry", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := l.hc.Do(req)
	code := 0
	if err == nil {
		_, _ = readBody(resp.Body)
		resp.Body.Close()
		code = resp.StatusCode
	}
	if code == 202 {
		l.lat.add(time.Since(start))
	}
	l.count(code)
	return code
}

// runCrawlers runs the simulated crawlers until stop, each reporting every
// interval (staggered), crawler i to instance addrs[i % len(addrs)].
func (l *telemetryLoad) runCrawlers(crawlers []*simCrawler, addrs []string, interval time.Duration, stop <-chan struct{}) *sync.WaitGroup {
	var wg sync.WaitGroup
	for i, c := range crawlers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case <-time.After(time.Duration(i) * interval / time.Duration(len(crawlers))):
			case <-stop:
				return
			}
			tk := time.NewTicker(interval)
			defer tk.Stop()
			for {
				l.send(addrs[i%len(addrs)], c.token, c.report(interval))
				select {
				case <-stop:
					return
				case <-tk.C:
				}
			}
		}()
	}
	return &wg
}

func listenAddr(t *testing.T, p *harnessProc) string {
	t.Helper()
	for _, l := range bytes.Split([]byte(p.out.String()), []byte("\n")) {
		if i := bytes.Index(l, []byte("ingest listening on ")); i >= 0 {
			return string(bytes.TrimSpace(l[i+len("ingest listening on "):]))
		}
	}
	t.Fatalf("no listen address:\n%s", p.out.String())
	return ""
}

func TestTelemetryQualifyC4(t *testing.T) {
	bin := buildBinary(t)
	dsn := initializedDatabase(t, bin)
	a := startIngest(t, bin, dsn, "MAGNETICO_INGEST_STATS_DISABLED=false")
	b := startIngest(t, bin, dsn, "MAGNETICO_INGEST_STATS_DISABLED=false")
	defer stopIngest(t, a)
	defer stopIngest(t, b)
	addrs := []string{listenAddr(t, a), listenAddr(t, b)}
	var crawlers []*simCrawler
	for i := range 50 {
		crawlers = append(crawlers, &simCrawler{token: registerCrawler(t, bin, dsn, fmt.Sprintf("q4-%02d", i)), sess: telemetry.NewSessionID(), start: time.Now()})
	}
	load := &telemetryLoad{hc: &http.Client{Timeout: 15 * time.Second}}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	stop := make(chan struct{})
	wg := load.runCrawlers(crawlers, addrs, 15*time.Second, stop)
	maxConns := map[string]int64{}
	deadline := time.Now().Add(qualifyDuration("MAGNETICO_TELEMETRY_C4", 3*time.Minute))
	for time.Now().Before(deadline) {
		rows, err := conn.Query(ctx, `SELECT application_name, count(*) FROM pg_stat_activity WHERE datname = current_database() GROUP BY 1`)
		if err == nil {
			for rows.Next() {
				var app string
				var n int64
				if rows.Scan(&app, &n) == nil {
					maxConns[app] = max(maxConns[app], n)
				}
			}
			rows.Close()
		}
		time.Sleep(time.Second)
	}
	close(stop)
	wg.Wait()
	// A burst: 40 concurrent reports to one instance; at most 2 are inside
	// the authenticator at once, the rest get 503 busy or wait their turn.
	burst := &telemetryLoad{hc: &http.Client{Timeout: 15 * time.Second}}
	var bw sync.WaitGroup
	for i := range 40 {
		bw.Add(1)
		go func() {
			defer bw.Done()
			c := crawlers[i%len(crawlers)]
			burst.send(addrs[0], c.token, c.report(15*time.Second))
		}()
	}
	bw.Wait()
	var stored, dup, rows int64
	_ = conn.QueryRow(ctx, `SELECT COALESCE(sum(reports_stored), 0), COALESCE(sum(reports_duplicate), 0) FROM magnetico_stats.crawler_telemetry_state`).Scan(&stored, &dup)
	_ = conn.QueryRow(ctx, `SELECT count(*) FROM magnetico_stats.crawler_telemetry_minute`).Scan(&rows)
	res := map[string]any{
		"crawlers": len(crawlers), "instances": 2, "interval_s": 15,
		"report_latency_ms_p50": load.lat.pct(0.50), "report_latency_ms_p95": load.lat.pct(0.95), "report_latency_ms_p99": load.lat.pct(0.99),
		"report_latency_ms_max": load.lat.pct(1), "status_counts": load.codes(), "burst_status_counts": burst.codes(),
		"reports_stored": stored, "reports_duplicate": dup, "minute_rows": rows, "max_connections_by_application": maxConns,
	}
	qualifyOut(t, "c4", res)
	if p99 := load.lat.pct(0.99); p99 > 50 {
		t.Errorf("report latency p99 %.1f ms > 50 ms", p99)
	}
	for _, app := range []string{"magnetico-telemetry"} {
		if maxConns[app] > 2*2 { // two instances
			t.Errorf("%s used %d connections", app, maxConns[app])
		}
	}
}

// admissionProducer admits records at a fixed rate, recording latency.
type admissionProducer struct {
	lat      latencies
	acked    atomic.Int64
	statuses sync.Map
	stop     chan struct{}
	wg       sync.WaitGroup
	seq      atomic.Int64
}

func startAdmission(addr, token string, rate int, prefix string) *admissionProducer {
	p := &admissionProducer{stop: make(chan struct{})}
	hc := &http.Client{Timeout: 30 * time.Second}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		tk := time.NewTicker(250 * time.Millisecond)
		defer tk.Stop()
		per := max(1, rate/4)
		for {
			select {
			case <-p.stop:
				return
			case <-tk.C:
			}
			var raws []json.RawMessage
			for range per {
				n := p.seq.Add(1)
				var h [20]byte
				copy(h[:], sha1Sum(prefix+strconv.FormatInt(n, 10)))
				rec, err := record.Encode(record.Record{InfoHash: h, Name: fmt.Sprintf("q2 %s %08d", prefix, n), TotalSize: 10,
					DiscoveredOn: 1_800_000_000 + n, Files: []persistence.File{{Path: "f.bin", Size: 10}}}, codec.DefaultLimits())
				if err == nil {
					raws = append(raws, rec)
				}
			}
			body, _ := json.Marshal(map[string]any{"records": raws})
			req, _ := http.NewRequest("POST", "http://"+addr+"/api/ingest/v1/torrents", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			start := time.Now()
			resp, err := hc.Do(req)
			code := 0
			if err == nil {
				_, _ = readBody(resp.Body)
				resp.Body.Close()
				code = resp.StatusCode
			}
			if code == 202 {
				p.lat.add(time.Since(start))
				p.acked.Add(int64(len(raws)))
			}
			v, _ := p.statuses.LoadOrStore(code, new(atomic.Int64))
			v.(*atomic.Int64).Add(1)
		}
	}()
	return p
}

func (p *admissionProducer) halt() map[string]int64 {
	close(p.stop)
	p.wg.Wait()
	out := map[string]int64{}
	p.statuses.Range(func(k, v any) bool { out[strconv.Itoa(k.(int))] = v.(*atomic.Int64).Load(); return true })
	return out
}

func TestTelemetryQualifyC2(t *testing.T) {
	bin := buildBinary(t)
	dsn := initializedDatabase(t, bin)
	ing := startIngest(t, bin, dsn, "MAGNETICO_INGEST_STATS_DISABLED=false")
	defer stopIngest(t, ing)
	addr := listenAddr(t, ing)
	token := registerCrawler(t, bin, dsn, "q2-delivery")
	var crawlers []*simCrawler
	for i := range 4 {
		crawlers = append(crawlers, &simCrawler{token: registerCrawler(t, bin, dsn, fmt.Sprintf("q2-tel-%d", i)), sess: telemetry.NewSessionID(), start: time.Now()})
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	d := qualifyDuration("MAGNETICO_TELEMETRY_C2", 2*time.Minute)
	flushSeq := func() int64 {
		var n int64
		_ = conn.QueryRow(ctx, `SELECT COALESCE(max(last_flush_seq), 0) FROM magnetico_stats.ingest_instances`).Scan(&n)
		return n
	}
	for _, cond := range []string{"control-no-telemetry", "telemetry-on", "telemetry-tables-locked", "control-no-telemetry-2"} {
		var lockTx pgx.Tx
		if cond == "telemetry-tables-locked" {
			lconn, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer lconn.Close(ctx)
			if lockTx, err = lconn.Begin(ctx); err != nil {
				t.Fatal(err)
			}
			for _, n := range opstats.GroupTableNames(opstats.GroupTelemetry) {
				if _, err := lockTx.Exec(ctx, `LOCK TABLE magnetico_stats.`+n+` IN ACCESS EXCLUSIVE MODE`); err != nil {
					t.Fatal(err)
				}
			}
		}
		load := &telemetryLoad{hc: &http.Client{Timeout: 15 * time.Second}}
		stop := make(chan struct{})
		var wg *sync.WaitGroup
		if cond == "telemetry-on" || cond == "telemetry-tables-locked" {
			wg = load.runCrawlers(crawlers, []string{addr}, 15*time.Second, stop)
		}
		seq0 := flushSeq()
		p := startAdmission(addr, token, 200, cond)
		time.Sleep(d)
		codes := p.halt()
		close(stop)
		if wg != nil {
			wg.Wait()
		}
		seq1 := flushSeq()
		if lockTx != nil {
			_ = lockTx.Rollback(ctx)
		}
		res := map[string]any{"cond": cond, "seconds": d.Seconds(), "target_records_per_s": 200,
			"admitted_records_per_s": float64(p.acked.Load()) / d.Seconds(),
			"admission_ms_p50":       p.lat.pct(0.50), "admission_ms_p95": p.lat.pct(0.95), "admission_ms_p99": p.lat.pct(0.99),
			"submit_status_counts": codes, "telemetry_status_counts": load.codes(), "statistics_flushes_committed": seq1 - seq0}
		qualifyOut(t, "c2", res)
		if codes["503"] > 0 {
			t.Errorf("%s: submit answered 503 %d times", cond, codes["503"])
		}
		if seq1-seq0 < 1 {
			t.Errorf("%s: no statistics flush committed", cond)
		}
	}
}

// seedTelemetryFixture registers five crawlers (c8-reporting, c8-stale, c8-silent, c8-stopped, c8-never) and
// writes the telemetry rows of the C8 browser check: the latest snapshots, and one hour of minute, 5-minute and
// hourly rows for the reporting crawler with a gap, a multi-session bucket, a gap-spanning bucket and a sparse
// bucket. It returns the crawler ids by short name. Also used by the accessibility browser check.
func seedTelemetryFixture(t *testing.T, bin, dsn string) map[string]string {
	t.Helper()
	ids := map[string]string{}
	for _, n := range []string{"reporting", "stale", "silent", "stopped", "never"} {
		registerCrawler(t, bin, dsn, "c8-"+n)
		ids[n] = sqlString(t, dsn, `SELECT crawler_id::text FROM magnetico_ingest.crawlers WHERE name = $1`, "c8-"+n)
	}
	latest := func(id string, age string, ended bool) {
		cols := []string{"crawler_id", "last_report_at", "session_id", "seq", "session_started_at", "uptime_ms", "clock_skew_ms", "ended",
			"build_version", "build_commit", "build_go", "build_os", "build_arch"}
		vals := []string{"'" + id + "'", "now() - interval '" + age + "'", "gen_random_uuid()", "60", "now() - interval '2 hours'", "7200000", "-12000",
			strconv.FormatBool(ended), "'0.8.0'", "'63b2585c'", "'go1.27.4'", "'linux'", "'amd64'"}
		for _, c := range telemetry.Config {
			cols = append(cols, opstats.TelemetryConfigColumn(c.Key))
			switch {
			case c.Key == "telemetry_interval_s":
				vals = append(vals, "60")
			case c.Key == "leech_max_active":
				vals = append(vals, "32")
			case c.Kind == telemetry.ConfigBool:
				vals = append(vals, "false")
			default:
				vals = append(vals, strconv.FormatInt(max(c.Min, 1), 10))
			}
		}
		cols = append(cols, "leech_active_last", "queue_bytes_last")
		vals = append(vals, "20", "1048576")
		sqlExec(t, dsn, `INSERT INTO magnetico_stats.crawler_telemetry_latest (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(vals, ", ")+`)`)
	}
	latest(ids["reporting"], "20 seconds", false)
	latest(ids["stale"], "8 minutes", false)
	latest(ids["silent"], "3 hours", false)
	latest(ids["stopped"], "2 days", true)
	sqlExec(t, dsn, `INSERT INTO magnetico_stats.crawler_telemetry_state (crawler_id, reports_stored, reports_duplicate, reports_missing) VALUES ($1, 55, 1, 3)`, ids["reporting"])
	// One hour of minute rows with a gap (minutes 20–25 back), a multi-session
	// bucket (10 back), a gap-spanning bucket (19 back) and a sparse bucket (30 back).
	counters := make([]string, len(telemetry.Counters))
	for i, c := range telemetry.Counters {
		counters[i] = c.Key
	}
	for back := 1; back <= 59; back++ {
		if back >= 20 && back <= 25 {
			continue
		}
		cms, gap, multi, n := 60000, 0, "false", 60
		switch back {
		case 10:
			multi = "true"
		case 19:
			cms, gap = 420000, 1
		case 30:
			n = 20
		}
		vals := make([]string, len(counters))
		for i := range vals {
			vals[i] = strconv.Itoa((back*37 + i*11) % 900)
		}
		for _, tbl := range opstats.TelemetrySeriesTables {
			sqlExec(t, dsn, `INSERT INTO magnetico_stats.`+tbl+` AS t (crawler_id, bucket_start, counter_ms, reports, sessions_started, gap_reports, session_id, multi_session, saturated,
`+strings.Join(counters, ", ")+`, leech_active_min, leech_active_max, leech_active_sum, leech_active_n, queue_bytes_min, queue_bytes_max, queue_bytes_sum, queue_bytes_n)
VALUES ($1, date_trunc($2, now() - make_interval(mins => $3), 'UTC') `+map[string]string{"crawler_telemetry_5min": "- make_interval(mins => (EXTRACT(minute FROM now() - make_interval(mins => $3)))::integer % 5)"}[tbl]+`,
 $4, 1, 0, $5, gen_random_uuid(), `+multi+`, 0, `+strings.Join(vals, ", ")+`, 5, 30, 18 * $6::bigint, $6, 1000, 2000, 1500, 1)
ON CONFLICT (crawler_id, bucket_start) DO UPDATE SET reports = t.reports + 1, multi_session = true`,
				ids["reporting"], map[string]string{"crawler_telemetry_minute": "minute", "crawler_telemetry_5min": "minute", "crawler_telemetry_hour": "hour"}[tbl], back, cms, gap, n)
		}
	}
	return ids
}

// TestTelemetryQualifyC8Browser prepares the real web binary with telemetry
// of five crawlers (reporting with gaps, multi-session, gap-spanning and
// sparse buckets; stale; not reporting; stopped; never reported), signs in as
// an administrator and hands the session to the headless-browser driver
// (docs/wip/11-measurements/c8-browser.js) through
// MAGNETICO_TELEMETRY_C8_HANDOFF, then waits for its result file. A second
// phase makes the telemetry migration pending (telemetry unavailable).
func TestTelemetryQualifyC8Browser(t *testing.T) {
	handoff := os.Getenv("MAGNETICO_TELEMETRY_C8_HANDOFF")
	if handoff == "" {
		t.Skip("MAGNETICO_TELEMETRY_C8_HANDOFF is not set")
	}
	bin := buildBinary(t)
	dsn := initializedDatabase(t, bin)
	const pw = "c8-browser-password-1"
	for _, args := range [][]string{{"user", "add", "root"}, {"user", "set-password", "root"}, {"user", "set-role", "root", "admin"}} {
		stdin := ""
		if args[1] == "set-password" {
			stdin = pw + "\n"
		}
		if out, errOut, code := runWebAdminBinary(t, bin, dsn, stdin, nil, args...); code != 0 {
			t.Fatalf("%v: %d %s%s", args, code, out, errOut)
		}
	}
	ids := seedTelemetryFixture(t, bin, dsn)
	w := startWeb(t, bin, dsn, "http")
	defer stopWeb(t, w)
	br := newBrowser(t, w.addr)
	if resp := br.login("root", pw); resp.StatusCode != 303 {
		t.Fatalf("login %d", resp.StatusCode)
	}
	u, _ := url.Parse("http://" + w.addr)
	var cookies []map[string]string
	for _, c := range br.c.Jar.Cookies(u) {
		cookies = append(cookies, map[string]string{"name": c.Name, "value": c.Value})
	}
	result := handoff + ".result"
	_ = os.Remove(result)
	for phase := 1; phase <= 2; phase++ {
		if phase == 2 {
			// The telemetry migration pending: the whole statistics section is
			// pending and telemetry unavailable (after the 10 s cache).
			sqlExec(t, dsn, `DELETE FROM magnetico_stats.schema_migrations WHERE id LIKE '%__add_crawler_telemetry'`)
			time.Sleep(11 * time.Second)
		}
		b, _ := json.Marshal(map[string]any{"base": "http://" + w.addr, "cookies": cookies, "ids": ids, "phase": phase})
		if err := os.WriteFile(handoff, b, 0o600); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Minute)
		for {
			raw, err := os.ReadFile(result)
			if err == nil && bytes.Contains(raw, []byte(fmt.Sprintf(`"phase":%d`, phase))) {
				qualifyOut(t, "c8", json.RawMessage(bytes.TrimSpace(raw)))
				if !bytes.Contains(raw, []byte(`"ok":true`)) {
					t.Errorf("phase %d failed: %s", phase, raw)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("no browser result for phase %d", phase)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	_ = os.Remove(handoff)
}
