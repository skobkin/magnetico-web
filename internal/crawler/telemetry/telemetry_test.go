package telemetry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/dht/mainline"
	"github.com/skobkin/magnetico-web/internal/crawler"
	"github.com/skobkin/magnetico-web/internal/crawlqueue"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/metadata"
)

const token = "test-token-0123456789abcdef0123456789abcdef"

type fakePipeline struct {
	failing atomic.Bool
	buffer  atomic.Int64
	oldest  time.Time
	known   bool
}

func (f *fakePipeline) PrecheckBuffered() int           { return int(f.buffer.Load()) }
func (f *fakePipeline) OldestQueued() (time.Time, bool) { return f.oldest, f.known }
func (f *fakePipeline) DeliveryFailing() bool           { return f.failing.Load() }

type fakeQueue struct{ s crawlqueue.Stats }

func (f fakeQueue) Stats() crawlqueue.Stats { return f.s }

type fakeSink struct{ active atomic.Int64 }

func (f *fakeSink) Active() int { return int(f.active.Load()) }
func (f *fakeSink) Outcomes() metadata.RetrievalStats {
	return metadata.RetrievalStats{Succeeded: 5, Timeout: 3, TimeoutConnect: 1}
}

type fakeDHT struct{}

func (fakeDHT) RoutingTableNodes() int { return 42 }

type fakeEgress struct{}

func (fakeEgress) Counts() (uint64, uint64, uint64) { return 1, 2, 3 }

// recorder answers with scripted results and keeps every decoded report.
type recorder struct {
	mu       sync.Mutex
	reports  []*wire.Report
	results  []crawler.TelemetryResult
	inFlight atomic.Int32
	overlap  atomic.Bool
	hold     time.Duration
}

func (r *recorder) SendTelemetry(ctx context.Context, body []byte) crawler.TelemetryResult {
	if r.inFlight.Add(1) > 1 {
		r.overlap.Store(true)
	}
	defer r.inFlight.Add(-1)
	if r.hold > 0 {
		time.Sleep(r.hold)
	}
	rep, err := wire.Decode(body)
	if err != nil {
		panic(fmt.Sprintf("the reporter sent an undecodable report: %v", err))
	}
	if err := rep.Validate(); err != nil {
		panic(fmt.Sprintf("the reporter sent an invalid report: %v\n%s", err, body))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reports = append(r.reports, rep)
	if len(r.results) == 0 {
		return crawler.TelemetryResult{Status: 202}
	}
	res := r.results[0]
	r.results = r.results[1:]
	return res
}

func (r *recorder) all() []*wire.Report {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*wire.Report(nil), r.reports...)
}

func testConfig() [wire.NumConfig]int64 {
	var c [wire.NumConfig]int64
	for i, k := range wire.Config {
		c[i] = k.Min
	}
	c[wire.ConfigIndex("telemetry_interval_s")] = 60
	return c
}

func newReporter(send Sender, interval time.Duration, logf func(string, ...any)) (*Reporter, *fakePipeline, *fakeSink) {
	p, s := &fakePipeline{}, &fakeSink{}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	r := New(Sources{
		Counters: &crawler.Counters{}, Pipeline: p, Queue: fakeQueue{crawlqueue.Stats{QueueRecords: 3, QueueBytes: 300, WALBytes: 4096}},
		Sink: s, DHT: fakeDHT{}, Egress: fakeEgress{},
		dhtCounters: func() mainline.CounterSnapshot {
			return mainline.CounterSnapshot{MessagesReceived: 10, MessagesSent: 20}
		},
	}, Options{
		Interval: interval, Send: send, Log: crawler.NewLogger(crawler.LevelDebug, logf),
		Build: BuildOf("0.8.0", "63b2585c", "go1.27.4", "linux", "amd64"), Config: testConfig(),
		samplePeriod: 5 * time.Millisecond,
	})
	return r, p, s
}

func TestReportsAreValidAndCarryTheSources(t *testing.T) {
	rec := &recorder{}
	r, p, s := newReporter(rec, time.Hour, nil)
	p.known, p.oldest = true, time.Now().Add(-90*time.Second)
	s.active.Store(7)
	r.src.Counters.DHTResults.Add(11)
	r.src.Counters.PrecheckUnsentHashes.Add(4)
	r.acc.add(7, 1, 0)
	r.acc.add(9, 3, 1)
	r.tick(context.Background())
	got := rec.all()
	if len(got) != 1 {
		t.Fatalf("%d reports", len(got))
	}
	rep := got[0]
	if rep.Seq != 1 || rep.IntervalMs != rep.UptimeMs || rep.Final {
		t.Fatalf("first report: seq %d interval %d uptime %d", rep.Seq, rep.IntervalMs, rep.UptimeMs)
	}
	checks := map[string]int64{
		"dht_results": 11, "precheck_unsent_hashes": 4, "dht_messages_sent": 20, "retrieval_succeeded": 5,
		"retrieval_failed_timeout_connect": 1, "egress_refused_tcp": 3,
	}
	for k, want := range checks {
		if v := rep.Counters[wire.CounterIndex(k)]; v != want {
			t.Errorf("%s = %d, want %d", k, v, want)
		}
	}
	if g := rep.Gauges[wire.GaugeIndex("leech_active")]; g != (wire.Gauge{Present: true, Last: 9, Min: 7, Max: 9, Sum: 16, N: 2}) {
		t.Errorf("leech_active %+v", g)
	}
	if g := rep.Gauges[wire.GaugeIndex("delivery_failing")]; g.Sum != 1 || g.N != 2 {
		t.Errorf("delivery_failing %+v", g)
	}
	if g := rep.Gauges[wire.GaugeIndex("delivery_oldest_age_s")]; !g.Present || g.Last < 89 || g.Last > 95 {
		t.Errorf("delivery_oldest_age_s %+v", g)
	}
	if g := rep.Gauges[wire.GaugeIndex("dht_routing_table_nodes")]; g.Last != 42 || g.N != 1 {
		t.Errorf("routing table %+v", g)
	}
	// The next report: the accumulators were swapped, so 1 Hz gauges are null.
	p.known = false
	r.tick(context.Background())
	rep = rec.all()[1]
	if rep.Seq != 2 || rep.Gauges[wire.GaugeIndex("leech_active")].Present || rep.Gauges[wire.GaugeIndex("delivery_oldest_age_s")].Present {
		t.Fatalf("second report: seq %d %+v", rep.Seq, rep.Gauges)
	}
	if rep.SessionID != got[0].SessionID {
		t.Fatal("the session changed within a process")
	}
}

func TestStatusPaths(t *testing.T) {
	interval := time.Minute
	for _, tc := range []struct {
		name  string
		res   crawler.TelemetryResult
		pause time.Duration // 0: no pause
	}{
		{"stored", crawler.TelemetryResult{Status: 202}, 0},
		{"invalid", crawler.TelemetryResult{Status: 400, Code: "invalid_report"}, LongPause},
		{"unsupported", crawler.TelemetryResult{Status: 400, Code: "unsupported_version"}, LongPause},
		{"too large", crawler.TelemetryResult{Status: 413}, LongPause},
		{"media type", crawler.TelemetryResult{Status: 415}, LongPause},
		{"old ingest", crawler.TelemetryResult{Status: 404}, LongPause},
		{"old ingest 405", crawler.TelemetryResult{Status: 405}, LongPause},
		{"unauthorized", crawler.TelemetryResult{Status: 401}, 0},
		{"rate limited short", crawler.TelemetryResult{Status: 429, RetryAfter: time.Second}, interval},
		{"rate limited long", crawler.TelemetryResult{Status: 429, RetryAfter: 2 * time.Hour}, MaxPause},
		{"unavailable", crawler.TelemetryResult{Status: 503, RetryAfter: 600 * time.Second}, 10 * time.Minute},
		{"unavailable no header", crawler.TelemetryResult{Status: 503}, interval},
		{"server error", crawler.TelemetryResult{Status: 500}, 0},
		{"timeout", crawler.TelemetryResult{Cause: "timeout"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{results: []crawler.TelemetryResult{tc.res}}
			r, _, _ := newReporter(rec, interval, nil)
			before := time.Now()
			r.tick(context.Background())
			after := time.Now()
			if (tc.res.Status == 202) != (r.failed == 0) {
				t.Fatalf("failed = %d", r.failed)
			}
			switch {
			case tc.pause == 0 && !r.pausedUntil.IsZero():
				t.Fatalf("paused until %v", r.pausedUntil)
			case tc.pause > 0:
				// The pause starts at some moment during the tick.
				if r.pausedUntil.Before(before.Add(tc.pause)) || r.pausedUntil.After(after.Add(tc.pause)) {
					t.Fatalf("pause %v, want %v", r.pausedUntil.Sub(before), tc.pause)
				}
			}
		})
	}
}

func TestSeqCountsTransmittedReportsOnly(t *testing.T) {
	rec := &recorder{results: []crawler.TelemetryResult{{Status: 500}, {Status: 429, RetryAfter: time.Hour}}}
	r, _, _ := newReporter(rec, time.Minute, nil)
	ctx := context.Background()
	r.tick(ctx) // seq 1, fails (500): no pause
	r.tick(ctx) // seq 2, rate limited: paused
	r.tick(ctx) // paused
	r.tick(ctx) // paused
	r.pausedUntil = time.Now().Add(-time.Millisecond)
	r.tick(ctx) // seq 3
	got := rec.all()
	if len(got) != 3 {
		t.Fatalf("%d reports", len(got))
	}
	for i, rep := range got {
		if rep.Seq != int64(i+1) {
			t.Fatalf("report %d has seq %d", i, rep.Seq)
		}
	}
	last := got[2]
	if f, p := last.Counters[wire.CounterIndex("telemetry_failed")], last.Counters[wire.CounterIndex("telemetry_paused_ticks")]; f != 2 || p != 2 {
		t.Fatalf("telemetry_failed %d paused_ticks %d, want 2 and 2", f, p)
	}
	if last.IntervalMs > last.UptimeMs || got[1].IntervalMs < 1 {
		t.Fatal("interval bounds")
	}
}

// waitUntil polls cond until it holds. The deadline only ends a test that
// would otherwise hang: nothing is asserted about how long cond takes.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNoOverlappingSends(t *testing.T) {
	// Every send outlasts several reporter ticks.
	rec := &recorder{hold: 30 * time.Millisecond}
	r, _, _ := newReporter(rec, 10*time.Millisecond, nil)
	r.Start()
	defer r.Shutdown(false)
	waitUntil(t, "three reports", func() bool { return len(rec.all()) >= 3 })
	r.Shutdown(false)
	if rec.overlap.Load() {
		t.Fatal("two sends overlapped")
	}
}

// The samples are read from the accumulator, not from a report: a report
// carries at most interval_ms/1000+2 samples of a 1 Hz gauge and sends null
// above that, which the compressed sample period of the tests exceeds as soon
// as a goroutine is scheduled late.
func TestTheSamplerRuns(t *testing.T) {
	r, _, s := newReporter(&recorder{}, time.Hour, nil)
	s.active.Store(3)
	r.Start()
	defer r.Shutdown(false)
	waitUntil(t, "a 1 Hz sample", func() bool {
		r.acc.mu.Lock()
		defer r.acc.mu.Unlock()
		return r.acc.leech.g.Present && r.acc.leech.g.Last == 3
	})
}

func TestAccumulatorCap(t *testing.T) {
	var a accumulator
	for i := int64(0); i < wire.MaxSamples+100; i++ {
		v := int64(5)
		if i >= wire.MaxSamples {
			v = 1000 // after the cap: ignored
		}
		a.add(v)
	}
	if a.g.N != wire.MaxSamples || a.g.Max != 5 || a.g.Sum != 5*wire.MaxSamples {
		t.Fatalf("%+v", a.g)
	}
	a.add(wire.GaugeMax + 10) // clamped, and ignored at the cap anyway
	var b accumulator
	b.add(wire.GaugeMax + 10)
	if b.g.Last != wire.GaugeMax {
		t.Fatalf("not clamped: %+v", b.g)
	}
}

func TestDisabledSendsNothing(t *testing.T) {
	rec := &recorder{}
	r, _, _ := newReporter(rec, 5*time.Millisecond, nil)
	r.opt.Disabled = true
	r.Start()
	time.Sleep(50 * time.Millisecond)
	r.Shutdown(true)
	if len(rec.all()) != 0 {
		t.Fatal("a disabled reporter sent a report")
	}
}

func TestFinalReportAndPausedShutdown(t *testing.T) {
	rec := &recorder{}
	r, _, _ := newReporter(rec, time.Hour, nil)
	r.Start()
	r.Shutdown(true)
	got := rec.all()
	if len(got) != 1 || !got[0].Final || got[0].Seq != 1 {
		t.Fatalf("final report: %d reports", len(got))
	}
	// Paused: no final report.
	rec = &recorder{}
	r, _, _ = newReporter(rec, time.Hour, nil)
	r.Start()
	r.pausedUntil = time.Now().Add(time.Hour)
	r.Shutdown(true)
	if len(rec.all()) != 0 {
		t.Fatal("a paused reporter sent a final report")
	}
}

// With an endpoint that never answers, shutdown returns within 2.5 s: the
// periodic request is cancelled and the final report has a 2 s deadline.
// Log lines carry neither the token nor the report body.
func TestShutdownBoundWithAHangingEndpointAndLogPrivacy(t *testing.T) {
	release := make(chan struct{})
	arrived := make(chan struct{}, 8)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		arrived <- struct{}{}
		select {
		case <-release:
		case <-req.Context().Done():
		}
	}))
	defer ts.Close()
	defer close(release)
	client, err := crawler.NewClient(ts.URL, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	var logMu sync.Mutex
	var logs []string
	r, _, _ := newReporter(client, 20*time.Millisecond, func(f string, a ...any) {
		logMu.Lock()
		logs = append(logs, fmt.Sprintf(f, a...))
		logMu.Unlock()
	})
	r.Start()
	<-arrived
	start := time.Now()
	r.Shutdown(true)
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("shutdown took %v", d)
	}
	logMu.Lock()
	defer logMu.Unlock()
	for _, l := range logs {
		if strings.Contains(l, token) || strings.Contains(l, "session_id") || strings.Contains(l, ts.URL) || strings.Contains(l, "counters") {
			t.Fatalf("log line leaks: %s", l)
		}
	}
}

func TestClientStatusAndRetryAfter(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/ingest/v1/telemetry" || req.Header.Get("Authorization") != "Bearer "+token ||
			req.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "17")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"telemetry_unavailable","retryable":true}}`))
	}))
	defer ts.Close()
	client, err := crawler.NewClient(ts.URL, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	res := client.SendTelemetry(context.Background(), []byte(`{}`))
	if res.Status != 503 || res.Code != "telemetry_unavailable" || res.RetryAfter != 17*time.Second {
		t.Fatalf("%+v", res)
	}
}

func TestBuildOf(t *testing.T) {
	if b := BuildOf("0.8.0-rc3", "63b2585c63b2585c", "go1.27.4", "linux", "arm64"); !b.Valid() || b.Version != "0.8.0-rc3" {
		t.Fatalf("%+v", b)
	}
	b := BuildOf("weird version/../x", "63b2585c-dirty", "devel go1.28-abc", "Linux", "")
	if !b.Valid() || b.Version != "dev" || b.Commit != "unknown" || b.Go != "go0" || b.OS != "unknown" || b.Arch != "unknown" {
		t.Fatalf("%+v", b)
	}
}

// BenchmarkBuildReport measures the CPU of one report on the crawler: the
// accumulator swap, the counter and gauge reads (runtime/metrics, getrusage,
// /proc) and the JSON encoding (plan C3: ≤ 1 ms median).
func BenchmarkBuildReport(b *testing.B) {
	r, _, _ := newReporter(&recorder{}, time.Minute, nil)
	r.opt.readRuntime = ReadRuntime
	b.ReportAllocs()
	for b.Loop() {
		r.acc.add(3, 4, 0)
		rep := r.build(false)
		if _, err := rep.MarshalJSON(); err != nil {
			b.Fatal(err)
		}
	}
}
