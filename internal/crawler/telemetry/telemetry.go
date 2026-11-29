// Package telemetry is the crawler side of crawler telemetry
// (docs/specs/crawler-telemetry-v1.md §7): a sampler goroutine that takes the
// 1 Hz gauges and a reporter goroutine that builds one report per interval
// and sends it synchronously to ingest. Delivery is best effort: there is no
// retry and no queue, and nothing here can block crawling or delivery.
//
// Log lines carry status codes, error codes and counts only, never a token,
// a URL or a report body.
package telemetry

import (
	"context"
	"regexp"
	"sync"
	"time"

	"github.com/skobkin/magnetico-web/dht/mainline"
	"github.com/skobkin/magnetico-web/internal/crawler"
	"github.com/skobkin/magnetico-web/internal/crawlqueue"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/metadata"
)

// Timings (spec §7.3).
const (
	// FinalTimeout bounds the final report of a graceful shutdown.
	FinalTimeout = 2 * time.Second
	// MaxPause bounds a Retry-After pause; a 4xx pause lasts LongPause.
	MaxPause  = 15 * time.Minute
	LongPause = time.Hour
	// warnInterval: one warning per cause and hour.
	warnInterval = time.Hour
)

// processStart approximates the start of the process: package
// initialisation runs before main. Its monotonic reading is the origin of
// uptime_ms.
var processStart = time.Now()

// Sender posts one report (*crawler.Client).
type Sender interface {
	SendTelemetry(ctx context.Context, body []byte) crawler.TelemetryResult
}

// Pipeline is what telemetry reads from the delivery pipeline
// (*crawler.Pipeline).
type Pipeline interface {
	PrecheckBuffered() int
	OldestQueued() (time.Time, bool)
	DeliveryFailing() bool
}

// Sources are the read-only sources of a report. Every one is an atomic or
// an existing accessor; none adds a lock to a hot path.
type Sources struct {
	Counters *crawler.Counters
	Pipeline Pipeline
	Queue    interface{ Stats() crawlqueue.Stats }
	Sink     interface {
		Active() int
		Outcomes() metadata.RetrievalStats
	}
	DHT    interface{ RoutingTableNodes() int }
	Egress interface {
		Counts() (learned, udp, tcp uint64)
	}
	// dhtCounters defaults to mainline.Counters (tests replace it).
	dhtCounters func() mainline.CounterSnapshot
}

// Options configure a Reporter.
type Options struct {
	Interval time.Duration
	Disabled bool
	Send     Sender
	Build    wire.Build
	Config   [wire.NumConfig]int64
	Log      *crawler.Logger

	// Set by the package's tests only.
	samplePeriod time.Duration    // default 1 s
	now          func() time.Time // wall clock for sent_at and ages
	readRuntime  func() Runtime   // default ReadRuntime
}

// Reporter owns the sampler and reporter goroutines.
type Reporter struct {
	src Sources
	opt Options

	acc accumulators

	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Owned by the reporter goroutine until it has returned, then by Shutdown.
	seq         int64
	lastSent    time.Time // monotonic time of the last built report; zero before the first
	pausedUntil time.Time // monotonic
	failed      uint64
	paused      uint64
	warned      map[string]time.Time
	started     bool
}

// New builds a reporter; Start runs it.
func New(src Sources, opt Options) *Reporter {
	if opt.samplePeriod <= 0 {
		opt.samplePeriod = time.Second
	}
	if opt.now == nil {
		opt.now = time.Now
	}
	if opt.readRuntime == nil {
		opt.readRuntime = ReadRuntime
	}
	if src.dhtCounters == nil {
		src.dhtCounters = mainline.Counters
	}
	return &Reporter{src: src, opt: opt, warned: map[string]time.Time{}}
}

// Start launches the sampler and the reporter. A disabled reporter starts
// nothing and sends nothing.
func (r *Reporter) Start() {
	if r.opt.Disabled || r.started {
		return
	}
	r.started = true
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.wg.Add(2)
	go func() { defer r.wg.Done(); r.sample(ctx) }()
	go func() { defer r.wg.Done(); r.report(ctx) }()
}

// Shutdown stops both goroutines (cancelling a request in flight), then
// sends one final report with a FinalTimeout deadline unless telemetry is
// disabled or paused or final is false. It returns within FinalTimeout plus
// the goroutines' return.
func (r *Reporter) Shutdown(final bool) {
	if !r.started {
		return
	}
	r.cancel()
	r.wg.Wait()
	r.started = false
	if !final || r.isPaused(time.Now()) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), FinalTimeout)
	defer cancel()
	r.sendOnce(ctx, true)
}

func (r *Reporter) sample(ctx context.Context) {
	t := time.NewTicker(r.opt.samplePeriod)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var failing int64
		if r.src.Pipeline.DeliveryFailing() {
			failing = 1
		}
		r.acc.add(int64(r.src.Sink.Active()), int64(r.src.Pipeline.PrecheckBuffered()), failing)
	}
}

func (r *Reporter) report(ctx context.Context) {
	t := time.NewTicker(r.opt.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r.tick(ctx)
	}
}

// tick handles one reporter tick: a paused tick builds nothing and consumes
// no sequence number.
func (r *Reporter) tick(ctx context.Context) {
	if r.isPaused(time.Now()) {
		r.paused++
		return
	}
	r.sendOnce(ctx, false)
}

func (r *Reporter) isPaused(now time.Time) bool {
	return !r.pausedUntil.IsZero() && now.Before(r.pausedUntil)
}

// sendOnce builds a report, consuming a sequence number, and sends it
// synchronously. A report that is not acknowledged is counted and dropped.
func (r *Reporter) sendOnce(ctx context.Context, final bool) {
	rep := r.build(final)
	body, _ := rep.MarshalJSON()
	res := r.opt.Send.SendTelemetry(ctx, body)
	if res.Status == 202 {
		r.debugf("telemetry: report %d stored (HTTP 202)", rep.Seq)
		return
	}
	r.failed++
	r.handleFailure(res)
}

// handleFailure applies the pause rules of spec §3.2.
func (r *Reporter) handleFailure(res crawler.TelemetryResult) {
	now := time.Now()
	switch res.Status {
	case 400, 413, 415:
		r.pausedUntil = now.Add(LongPause)
		r.warn("refused", "telemetry: ingest refused a report (HTTP %d, code %q); telemetry pauses for %s. Check that ingest and the crawler run matching releases",
			res.Status, res.Code, LongPause)
	case 404, 405:
		r.pausedUntil = now.Add(LongPause)
		r.warn("missing", "telemetry: ingest does not offer the telemetry endpoint (HTTP %d; an older ingest); telemetry pauses for %s, delivery is not affected",
			res.Status, LongPause)
	case 401, 403:
		r.warn("auth", "telemetry: ingest refused the credentials (HTTP %d); the report was dropped", res.Status)
	case 429, 503:
		d := min(max(res.RetryAfter, r.opt.Interval), MaxPause)
		r.pausedUntil = now.Add(d)
		r.warn("unavailable", "telemetry: ingest cannot take reports now (HTTP %d, code %q); pausing for %s", res.Status, res.Code, d)
	case 0:
		r.warn("transport", "telemetry: sending a report failed (%s); it was dropped, the next interval sends a new one", res.Cause)
	default:
		r.warn("status", "telemetry: unexpected HTTP status %d; the report was dropped", res.Status)
	}
}

func (r *Reporter) warn(key, format string, args ...any) {
	if r.opt.Log == nil || !r.opt.Log.Enabled(crawler.LevelWarn) {
		return
	}
	now := time.Now()
	if t, ok := r.warned[key]; ok && now.Sub(t) < warnInterval {
		return
	}
	r.warned[key] = now
	r.opt.Log.Warnf(format, args...)
}

func (r *Reporter) debugf(format string, args ...any) {
	if r.opt.Log != nil && r.opt.Log.Enabled(crawler.LevelDebug) {
		r.opt.Log.Debugf(format, args...)
	}
}

// build assembles the next report and assigns its sequence number. It is
// called only to transmit the report at once.
func (r *Reporter) build(final bool) *wire.Report {
	mono := time.Now()
	r.seq++
	uptime := max(mono.Sub(processStart).Milliseconds(), 1)
	interval := uptime
	if r.seq > 1 {
		interval = min(max(mono.Sub(r.lastSent).Milliseconds(), 1), uptime)
	}
	r.lastSent = mono
	wall := r.opt.now()
	rep := &wire.Report{
		V: wire.Version, SessionID: sessionID(), Seq: r.seq, UptimeMs: min(uptime, wire.MaxUptimeMs),
		IntervalMs: min(interval, wire.MaxUptimeMs), SentAt: min(max(wall.UnixMilli(), wire.SentAtMin), wire.SentAtMax-1),
		Final: final, Build: r.opt.Build, Config: r.opt.Config,
	}
	q, rt := r.src.Queue.Stats(), r.opt.readRuntime()
	r.fillCounters(rep, q, rt)
	r.fillGauges(rep, wall, q, rt)
	// A 1 Hz gauge with more samples than its interval allows (a scheduling
	// anomaly) is sent as null rather than having the whole report refused.
	maxN := min(rep.IntervalMs/1000+2, wire.MaxSamples)
	for i, m := range wire.Gauges {
		if m.Sampling == wire.Hz1 && rep.Gauges[i].N > maxN {
			rep.Gauges[i] = wire.Gauge{}
		}
	}
	return rep
}

var (
	sessionOnce sync.Once
	session     wire.SessionID
)

// sessionID is random per crawler process (A4).
func sessionID() wire.SessionID {
	sessionOnce.Do(func() { session = wire.NewSessionID() })
	return session
}

func clampCounter(v uint64) int64 {
	if v > uint64(wire.Cap) {
		return wire.Cap
	}
	return int64(v)
}

func clampGauge(v int64) int64 { return min(max(v, 0), wire.GaugeMax) }

func (r *Reporter) fillCounters(rep *wire.Report, q crawlqueue.Stats, rt Runtime) {
	c := r.src.Counters
	d := r.src.dhtCounters()
	o := r.src.Sink.Outcomes()
	learned, udp, tcp := r.src.Egress.Counts()
	set := func(key string, v uint64) { rep.Counters[wire.CounterIndex(key)] = clampCounter(v) }
	nonneg := func(v int64) uint64 { return uint64(max(v, 0)) }
	set("dht_results", c.DHTResults.Load())
	set("dht_messages_received", d.MessagesReceived)
	set("dht_messages_sent", d.MessagesSent)
	set("dht_udp_read_errors", d.UDPReadErrors)
	set("dht_udp_write_errors", d.UDPWriteErrors)
	set("dht_bootstraps", d.Bootstraps)
	set("dht_rt_clearings", d.RTClearings)
	set("precheck_batches", c.PrecheckBatches.Load())
	set("precheck_requests", c.PrecheckRequests.Load())
	set("precheck_hashes_sent", c.PrecheckHashesSent.Load())
	set("precheck_existing", c.PrecheckExisting.Load())
	set("precheck_missing", c.PrecheckMissing.Load())
	set("precheck_unknown_response", c.PrecheckUnknownResponse.Load())
	set("precheck_failed_hashes", c.PrecheckFailedHashes.Load())
	set("precheck_cancelled_hashes", c.PrecheckCancelledHashes.Load())
	set("precheck_unsent_hashes", c.PrecheckUnsentHashes.Load())
	set("precheck_errors", c.PrecheckErrors.Load())
	set("precheck_dropped", c.PrecheckDropped.Load())
	set("leech_started", c.LeechStarted.Load())
	set("leech_joined", c.LeechJoined.Load())
	set("leech_busy", c.LeechBusy.Load())
	set("leech_gate", c.LeechGate.Load())
	set("retrieval_succeeded", o.Succeeded)
	set("retrieval_exhausted", o.Exhausted)
	set("retrieval_cancelled", o.Cancelled)
	set("retrieval_failed_connection", o.Connection)
	set("retrieval_failed_handshake", o.Handshake)
	set("retrieval_failed_timeout", o.Timeout)
	set("retrieval_failed_timeout_connect", o.TimeoutConnect)
	set("retrieval_failed_protocol", o.Protocol)
	set("enqueue_appended", c.EnqueueAppended.Load())
	set("enqueue_duplicate", c.EnqueueDuplicate.Load())
	set("enqueue_invalid", c.EnqueueInvalid.Load())
	set("enqueue_too_large", c.EnqueueTooLarge.Load())
	set("enqueue_errors", c.EnqueueErrors.Load())
	set("dropped_queue_full", c.DroppedQueueFull.Load())
	set("dropped_shutdown", c.DroppedShutdown.Load())
	set("queue_full_rejections", nonneg(q.FullRejections))
	set("queue_checkpoint_runs", nonneg(q.CheckpointRuns))
	set("queue_checkpoint_incomplete", nonneg(q.CheckpointIncomplete))
	set("queue_checkpoint_failures", nonneg(q.CheckpointFailures))
	set("queue_append_commits", nonneg(q.AppendCommits))
	set("queue_append_commit_ms", nonneg(q.AppendCommitNanos)/1e6)
	set("send_batches", c.SendBatches.Load())
	set("send_acked", c.SendAcked.Load())
	set("send_quarantined", c.SendQuarantined.Load())
	set("send_retryable", c.SendRetryable.Load())
	set("send_ambiguous", c.SendAmbiguous.Load())
	set("send_unauthorized", c.SendUnauthorized.Load())
	set("send_unrecognised", c.SendUnrecognised.Load())
	set("send_guard_trips", c.SendGuardTrips.Load())
	set("send_bisections", c.SendBisections.Load())
	set("egress_refused_learned", learned)
	set("egress_refused_udp", udp)
	set("egress_refused_tcp", tcp)
	set("cpu_ms", rt.CPUMs)
	set("gc_cycles", rt.GCCycles)
	set("telemetry_failed", r.failed)
	set("telemetry_paused_ticks", r.paused)
}

func (r *Reporter) fillGauges(rep *wire.Report, wall time.Time, q crawlqueue.Stats, rt Runtime) {
	at := func(key string, v int64) {
		v = clampGauge(v)
		rep.Gauges[wire.GaugeIndex(key)] = wire.Gauge{Present: true, Last: v, Min: v, Max: v, Sum: v, N: 1}
	}
	opt := func(key string, v int64, ok bool) {
		if ok {
			at(key, v)
		}
	}
	at("dht_routing_table_nodes", int64(r.src.DHT.RoutingTableNodes()))
	at("queue_records", q.QueueRecords)
	at("queue_bytes", q.QueueBytes)
	at("quarantine_records", q.QuarantineRecords)
	at("quarantine_bytes", q.QuarantineBytes)
	at("queue_wal_bytes", q.WALBytes)
	if t, ok := r.src.Pipeline.OldestQueued(); ok {
		at("delivery_oldest_age_s", int64(max(wall.Sub(t), 0)/time.Second))
	}
	at("go_memory_bytes", rt.GoMemoryBytes)
	at("heap_live_bytes", rt.HeapLiveBytes)
	at("goroutines", rt.Goroutines)
	opt("rss_bytes", rt.RSSBytes, rt.RSSOK)
	opt("open_fds", rt.OpenFDs, rt.OpenFDsOK)
	leech, buffer, failing := r.acc.swap()
	rep.Gauges[wire.GaugeIndex("leech_active")] = leech
	rep.Gauges[wire.GaugeIndex("precheck_buffer")] = buffer
	rep.Gauges[wire.GaugeIndex("delivery_failing")] = failing
}

// accumulator holds the statistics of one 1 Hz gauge since the last report.
type accumulator struct{ g wire.Gauge }

func (a *accumulator) add(v int64) {
	v = clampGauge(v)
	if a.g.N >= wire.MaxSamples {
		return // the cap: keep the min and max of the samples taken
	}
	if a.g.N == 0 {
		a.g = wire.Gauge{Present: true, Last: v, Min: v, Max: v, Sum: v, N: 1}
		return
	}
	a.g.Last, a.g.Min, a.g.Max, a.g.Sum, a.g.N = v, min(a.g.Min, v), max(a.g.Max, v), a.g.Sum+v, a.g.N+1
}

// accumulators are the three 1 Hz gauges under one small mutex.
type accumulators struct {
	mu                     sync.Mutex
	leech, buffer, failing accumulator
}

func (a *accumulators) add(leech, buffer, failing int64) {
	a.mu.Lock()
	a.leech.add(leech)
	a.buffer.add(buffer)
	a.failing.add(failing)
	a.mu.Unlock()
}

// swap returns the gauges since the last swap (null when no sample was
// taken) and starts new ones.
func (a *accumulators) swap() (leech, buffer, failing wire.Gauge) {
	a.mu.Lock()
	defer a.mu.Unlock()
	leech, buffer, failing = a.leech.g, a.buffer.g, a.failing.g
	a.leech, a.buffer, a.failing = accumulator{}, accumulator{}, accumulator{}
	return
}

// BuildOf returns the build fields of a report, replacing any value that
// does not match its grammar with a fixed placeholder, so an unusual version
// string never makes every report invalid.
func BuildOf(version, commit, goVersion, goos, goarch string) wire.Build {
	b := wire.Build{Version: version, Commit: commit, Go: goVersion, OS: goos, Arch: goarch}
	fix := func(field *string, placeholder string, ok func(wire.Build) bool) {
		if !ok(b) {
			*field = placeholder
		}
	}
	fix(&b.Version, "dev", func(b wire.Build) bool { return validField(wire.BuildVersionPattern, b.Version) })
	fix(&b.Commit, "unknown", func(b wire.Build) bool { return validField(wire.BuildCommitPattern, b.Commit) })
	fix(&b.Go, "go0", func(b wire.Build) bool { return validField(wire.BuildGoPattern, b.Go) })
	fix(&b.OS, "unknown", func(b wire.Build) bool { return validField(wire.BuildOSArchPattern, b.OS) })
	fix(&b.Arch, "unknown", func(b wire.Build) bool { return validField(wire.BuildOSArchPattern, b.Arch) })
	return b
}

func validField(pattern, v string) bool {
	return regexp.MustCompile(pattern).MatchString(v)
}
