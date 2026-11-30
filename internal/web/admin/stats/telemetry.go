package stats

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
)

// Crawler telemetry read model (docs/specs/crawler-telemetry-v1.md §8): the
// freshness of a crawler's telemetry, its latest snapshot and receipt
// diagnostics, and one chart group over a rolling range. Telemetry status is
// separate from the dashboard's statistics status inside an up schema; when
// the schema is not up, the whole statistics section follows #73.

// TelemetryState is the freshness of a crawler's telemetry (spec §8.4), in
// order of precedence.
type TelemetryState int

const (
	TelemetryUnavailable TelemetryState = iota
	TelemetryNone
	TelemetryStopped
	TelemetryReporting
	TelemetryStale
	TelemetryNotReporting
)

func (s TelemetryState) String() string {
	return [...]string{"unavailable", "no telemetry", "stopped", "reporting", "stale", "not reporting"}[s]
}

// TelemetryStaleAfter: beyond it a crawler is "not reporting".
const TelemetryStaleAfter = 15 * time.Minute

// ClassifyTelemetry applies the precedence of spec §8.4 to a readable latest
// snapshot (nil: none). age is measured on the database clock.
func ClassifyTelemetry(l *TelemetryLatest) TelemetryState {
	switch {
	case l == nil:
		return TelemetryNone
	case l.Ended:
		return TelemetryStopped
	case l.Age <= 2*time.Duration(clampInterval(l.IntervalS))*time.Second+30*time.Second:
		return TelemetryReporting
	case l.Age <= TelemetryStaleAfter:
		return TelemetryStale
	}
	return TelemetryNotReporting
}

// clampInterval bounds a stored telemetry_interval_s to its accepted range
// (15–900 s), so that no stored value can overflow the threshold arithmetic.
func clampInterval(v int64) int64 {
	c := telemetry.Config[telemetry.ConfigIndex("telemetry_interval_s")]
	return min(max(v, c.Min), c.Max)
}

// maxAge is the largest age a Duration holds.
const maxAge = time.Duration(math.MaxInt64)

// ageSeconds converts a database age in seconds (EXTRACT(EPOCH …)) to a
// Duration, saturating beyond about 285 years in either direction; a float
// outside the int64 range would otherwise convert to an arbitrary value.
func ageSeconds(f float64) time.Duration {
	const limit = 9e9 // s; 9e18 ns < 2^63
	switch {
	case math.IsNaN(f):
		return 0
	case f >= limit:
		return maxAge
	case f <= -limit:
		return -maxAge
	}
	return time.Duration(f * float64(time.Second))
}

// addAge grows an age by elapsed ≥ 0 without overflowing.
func addAge(age, elapsed time.Duration) time.Duration {
	if elapsed > 0 && age > maxAge-elapsed {
		return maxAge
	}
	return age + elapsed
}

// TelemetryBuild is the reported version.
type TelemetryBuild struct{ Version, Commit, Go, OS, Arch string }

// TelemetryLatest is the latest snapshot of a crawler (A10: no history).
type TelemetryLatest struct {
	LastReportAt     time.Time
	Age              time.Duration // database now() − last_report_at
	SessionStartedAt time.Time
	Seq              int64
	UptimeMs         int64
	ClockSkewMs      int64
	Ended            bool
	IntervalS        int64
	Build            TelemetryBuild
	Config           [telemetry.NumConfig]int64
	GaugeLast        [telemetry.NumGauges]*int64
}

// TelemetryReceipt are the receipt diagnostics (crawler_telemetry_state).
type TelemetryReceipt struct {
	Counts map[string]int64 // by opstats.TelemetryReceiptCounters name
}

// CurrentRate is one rate of the newest minute bucket that is neither
// suppressed nor empty.
type CurrentRate struct {
	Key   string
	Value float64
}

// CrawlerTelemetry is the telemetry part of the crawler page.
type CrawlerTelemetry struct {
	State   TelemetryState
	Problem string // why it is unavailable (names only)
	Latest  *TelemetryLatest
	Receipt *TelemetryReceipt
	// MultiSession24h: a minute bucket of the last 24 h had several sessions.
	MultiSession24h bool
	// Rates of the newest usable minute bucket, and its start.
	Rates     []CurrentRate
	RatesAt   time.Time
	available bool
}

// CrawlerDetail is the crawler page: the registry row (with its activity when
// the statistics are readable) and the telemetry.
type CrawlerDetail struct {
	Ingest         IngestStatus
	Crawler        *CrawlerRow // nil: unknown id
	StatsAvailable bool
	Telemetry      CrawlerTelemetry
}

// ErrNotFound: no crawler with that id is registered.
var ErrNotFound = errors.New("statistics: crawler not found")

// telemetryStatus says whether the telemetry tables can be read: the whole
// schema up by #73's status and SELECT on the telemetry group. Grants on the
// statistics tables play no part (spec §6.8).
func (r *Reader) telemetryStatus(ctx context.Context) (bool, string, error) {
	state, problem, err := r.groupState(ctx, opstats.GroupTelemetry)
	if err != nil {
		return false, "", err
	}
	return state == StateUp, problem, nil
}

// TelemetryReadTimeout bounds the telemetry reads of the crawler list and
// page, independently of the registry and activity reads in the same load
// (which the cache bounds to 3 s): a telemetry failure or timeout leaves the
// rest of the page intact and shows telemetry as unavailable.
var TelemetryReadTimeout = time.Second

// telemetryReadProblem is shown when the telemetry tables did not answer.
const telemetryReadProblem = "The crawler telemetry could not be read just now (the database did not answer in time or failed); the registry and activity are not affected."

// telemetryNotReadableProblem: the telemetry tables are not readable by
// configuration (the schema not up, or a telemetry privilege missing).
const telemetryNotReadableProblem = "The crawler telemetry tables cannot be read: the statistics schema is not up for this release or the web role lacks privileges on them; the crawler page names the cause."

// TelemetryUnavailableError: a telemetry series could not be read, and no
// last-known-good series of the query is cached. It is never an empty
// series: an empty series is a successful read without observations.
// Detail is controlled text (no SQL, no driver message).
type TelemetryUnavailableError struct {
	Detail string
	err    error
}

func (e *TelemetryUnavailableError) Error() string {
	return "statistics: crawler telemetry unavailable"
}
func (e *TelemetryUnavailableError) Unwrap() error { return e.err }

var latestColumns = func() string {
	cols := []string{"last_report_at", "EXTRACT(EPOCH FROM now() - last_report_at)", "session_started_at", "seq", "uptime_ms", "clock_skew_ms", "ended",
		"build_version", "build_commit", "build_go", "build_os", "build_arch"}
	for _, c := range telemetry.Config {
		switch c.Kind {
		case telemetry.ConfigBool:
			cols = append(cols, opstats.TelemetryConfigColumn(c.Key)+"::integer::bigint")
		default:
			cols = append(cols, opstats.TelemetryConfigColumn(c.Key)+"::bigint")
		}
	}
	for _, g := range telemetry.Gauges {
		cols = append(cols, g.Key+"_last")
	}
	return strings.Join(cols, ", ")
}()

func scanLatest(row pgx.Row) (*TelemetryLatest, error) {
	l := &TelemetryLatest{}
	var age float64
	dest := []any{&l.LastReportAt, &age, &l.SessionStartedAt, &l.Seq, &l.UptimeMs, &l.ClockSkewMs, &l.Ended,
		&l.Build.Version, &l.Build.Commit, &l.Build.Go, &l.Build.OS, &l.Build.Arch}
	for i := range l.Config {
		dest = append(dest, &l.Config[i])
	}
	for i := range l.GaugeLast {
		dest = append(dest, &l.GaugeLast[i])
	}
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	l.Age = ageSeconds(age)
	l.LastReportAt, l.SessionStartedAt = l.LastReportAt.UTC(), l.SessionStartedAt.UTC()
	l.IntervalS = l.Config[telemetry.ConfigIndex("telemetry_interval_s")]
	return l, nil
}

// crawlerTelemetry reads the telemetry of one crawler.
func (r *Reader) crawlerTelemetry(ctx context.Context, id string) (CrawlerTelemetry, error) {
	var t CrawlerTelemetry
	ok, problem, err := r.telemetryStatus(ctx)
	if err != nil {
		return t, err
	}
	if !ok {
		t.State, t.Problem = TelemetryUnavailable, problem
		return t, nil
	}
	t.available = true
	l, err := scanLatest(r.db.QueryRow(ctx, `SELECT `+latestColumns+` FROM magnetico_stats.crawler_telemetry_latest WHERE crawler_id = $1`, id))
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return t, err
	default:
		t.Latest = l
	}
	t.State = ClassifyTelemetry(t.Latest)
	rc := &TelemetryReceipt{Counts: map[string]int64{}}
	cols := strings.Join(opstats.TelemetryReceiptCounters, ", ")
	vals := make([]int64, len(opstats.TelemetryReceiptCounters))
	dest := make([]any, len(vals))
	for i := range vals {
		dest[i] = &vals[i]
	}
	switch err := r.db.QueryRow(ctx, `SELECT `+cols+` FROM magnetico_stats.crawler_telemetry_state WHERE crawler_id = $1`, id).Scan(dest...); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return t, err
	default:
		for i, c := range opstats.TelemetryReceiptCounters {
			rc.Counts[c] = vals[i]
		}
		t.Receipt = rc
	}
	if err := r.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM magnetico_stats.crawler_telemetry_minute
WHERE crawler_id = $1 AND bucket_start >= now() - interval '24 hours' AND multi_session)`, id).Scan(&t.MultiSession24h); err != nil {
		return t, err
	}
	// Current rates: the newest minute bucket that is neither suppressed nor empty.
	keys := make([]string, telemetry.NumCounters)
	for i, c := range telemetry.Counters {
		keys[i] = c.Key
	}
	counts := make([]int64, len(keys))
	var at time.Time
	var cms int64
	dest = []any{&at, &cms}
	for i := range counts {
		dest = append(dest, &counts[i])
	}
	switch err := r.db.QueryRow(ctx, `SELECT bucket_start, counter_ms, `+strings.Join(keys, ", ")+` FROM magnetico_stats.crawler_telemetry_minute
WHERE crawler_id = $1 AND NOT multi_session AND counter_ms > 0 ORDER BY bucket_start DESC LIMIT 1`, id).Scan(dest...); {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return t, err
	default:
		t.RatesAt = at.UTC()
		for i, k := range keys {
			t.Rates = append(t.Rates, CurrentRate{Key: k, Value: float64(counts[i]) / (float64(cms) / 1000)})
		}
	}
	return t, nil
}

// aged returns a copy whose ages grew by the time since the read.
func (t CrawlerTelemetry) aged(fetchedAt, now time.Time) CrawlerTelemetry {
	elapsed := now.Sub(fetchedAt)
	if elapsed <= 0 || t.Latest == nil {
		return t
	}
	l := *t.Latest
	l.Age = addAge(l.Age, elapsed)
	t.Latest = &l
	if t.available {
		t.State = ClassifyTelemetry(t.Latest)
	}
	return t
}

// Crawler returns the crawler page of a registered crawler (cached 10 s).
// An id that is not registered is ErrNotFound.
func (s *Service) Crawler(ctx context.Context, p access.Principal, id string) (CrawlerDetail, Freshness, error) {
	if err := p.Check(); err != nil {
		return CrawlerDetail{}, Freshness{}, err
	}
	d, at, stale, err := s.crawler.get(ctx, id, func(ctx context.Context) (CrawlerDetail, error) {
		ing, _, _, err := s.probe.get(ctx, struct{}{}, s.r.probeIngest)
		if err != nil {
			return CrawlerDetail{}, err
		}
		d := CrawlerDetail{Ingest: ing}
		if ing.State != IngestOK {
			return d, nil
		}
		state, _, err := s.r.schemaState(ctx)
		if err != nil {
			return CrawlerDetail{}, err
		}
		c, statsOK, err := withActivity(ctx, state == StateUp, func(ctx context.Context, statsUp bool) (*CrawlerRow, error) {
			return s.r.crawlerByID(ctx, id, statsUp)
		})
		d.StatsAvailable = statsOK
		if err != nil || c == nil {
			return d, err
		}
		d.Crawler = c
		// A telemetry failure or timeout, also one caused by the load's own
		// budget (ctx, detached from every caller) running out, keeps the
		// registry and activity already read (spec §8.5).
		tctx, cancel := context.WithTimeout(ctx, TelemetryReadTimeout)
		defer cancel()
		if d.Telemetry, err = s.r.crawlerTelemetry(tctx, id); err != nil {
			d.Telemetry = CrawlerTelemetry{State: TelemetryUnavailable, Problem: telemetryReadProblem}
		}
		return d, nil
	})
	if err != nil {
		return CrawlerDetail{}, Freshness{}, err
	}
	if d.Ingest.State == IngestOK && d.Crawler == nil {
		return d, Freshness{FetchedAt: at, Stale: stale}, ErrNotFound
	}
	if d.Crawler != nil && d.Crawler.Activity != nil {
		a := *d.Crawler.Activity
		a.SeenAgo += s.now().Sub(at)
		c := *d.Crawler
		c.Activity = &a
		d.Crawler = &c
	}
	d.Telemetry = d.Telemetry.aged(at, s.now())
	return d, Freshness{FetchedAt: at, Stale: stale}, nil
}

// crawlerByID reads one registry row (with its activity when statsUp).
func (r *Reader) crawlerByID(ctx context.Context, id string, statsUp bool) (*CrawlerRow, error) {
	sel := `c.crawler_id::text, c.name, c.enabled, c.created_at, c.token_rotated_at, c.disabled_at`
	from := ` FROM magnetico_ingest.crawlers c`
	if statsUp {
		sel += `, a.first_seen_at, a.last_seen_at, EXTRACT(EPOCH FROM now() - a.last_seen_at), host(a.last_ip), a.last_submit_at, a.records_received, a.records_enqueued,
 a.records_duplicate, a.bytes_body, a.exists_requests, a.exists_hashes, a.rejected_requests`
		from += ` LEFT JOIN magnetico_stats.crawler_activity a ON a.crawler_id = c.crawler_id`
	}
	rows, err := r.db.Query(ctx, `SELECT `+sel+from+` WHERE c.crawler_id = $1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page, err := scanCrawlerRows(rows, statsUp)
	if err != nil || len(page) == 0 {
		return nil, err
	}
	return &page[0], nil
}

// ---- series -------------------------------------------------------------------------

// Telemetry ranges (spec §8.3, A9).
const (
	RangeHour  = "hour"
	RangeDay   = "day"
	RangeWeek  = "week"
	RangeMonth = "month"
	RangeYear  = "year"
)

type rangeSpec struct {
	table string
	step  time.Duration
	n     int
	back  time.Duration // how far back end may move; 0: unbounded
}

var telemetryRanges = map[string]rangeSpec{
	RangeHour:  {opstats.TelemetryMinute, time.Minute, 60, 30 * 24 * time.Hour},
	RangeDay:   {opstats.TelemetryMinute, time.Minute, 1440, 30 * 24 * time.Hour},
	RangeWeek:  {opstats.Telemetry5Min, 5 * time.Minute, 2016, 365 * 24 * time.Hour},
	RangeMonth: {opstats.TelemetryHour, time.Hour, 720, 0},
	RangeYear:  {opstats.TelemetryHour, time.Hour, 8760, 0},
}

// telemetryEpoch bounds an unbounded range: no telemetry exists before it.
var telemetryEpoch = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

func resolutionName(step time.Duration) string {
	switch step {
	case time.Minute:
		return "minute"
	case 5 * time.Minute:
		return "5min"
	}
	return "hour"
}

// TelemetryQuery selects one chart group of one crawler over a rolling range
// ending at End (RFC 3339, aligned to the resolution; "" is now).
type TelemetryQuery struct {
	CrawlerID, Group, Range, End string
}

// TelemetryLine is one line of a chart group. Values are what is drawn: a
// rate per second over the observed report intervals, a gauge mean, or a
// derived ratio; null for a gap, an unmeasured gauge or a suppressed bucket.
// Counts are the bucket sums of a counter, never suppressed; Min and Max the
// gauge extremes.
type TelemetryLine struct {
	Key, Label, Unit, Group string
	Stack                   bool
	// Alert marks a line whose non-zero count in the range is a problem (see tline).
	Alert    bool
	Values   []*float64
	Counts   []*int64
	Min, Max []*int64
}

// TelemetrySeries is the answer of the series route.
type TelemetrySeries struct {
	Query          TelemetryQuery
	Resolution     string
	Buckets        []time.Time
	Open           []bool // the newest bucket, which can still receive reports
	Notes          [][]string
	Lines          []TelemetryLine
	Previous, Next string
}

type tline struct {
	key, label, unit, plot string
	stack                  bool
	// alert: a count above zero in the range is a problem an administrator
	// should see even when the chart is collapsed (not a normal load effect).
	alert bool
	kind  int // lineRate, lineGauge, lineCount, lineDerived
}

const (
	lineRate = iota
	lineGauge
	lineCount
	lineCPU
	lineSaturation
	lineFill
)

var telemetryGroups = map[string][]tline{
	"dht": {
		{key: "dht_results", label: "results", unit: "per_s", plot: "results per second"},
		{key: "dht_messages_received", label: "received", unit: "per_s", plot: "messages per second"},
		{key: "dht_messages_sent", label: "sent", unit: "per_s", plot: "messages per second"},
		{key: "dht_udp_read_errors", alert: true, label: "read errors", unit: "per_s", plot: "events per second"},
		{key: "dht_udp_write_errors", alert: true, label: "write errors", unit: "per_s", plot: "events per second"},
		{key: "dht_bootstraps", label: "bootstraps", unit: "per_s", plot: "events per second"},
		{key: "dht_rt_clearings", label: "routing-table clearings", unit: "per_s", plot: "events per second"},
		{key: "dht_routing_table_nodes", label: "nodes", unit: "count", plot: "routing-table nodes", kind: lineGauge},
	},
	"precheck": {
		{key: "precheck_existing", label: "existing", unit: "per_s", plot: "hashes per second", stack: true},
		{key: "precheck_missing", label: "missing", unit: "per_s", plot: "hashes per second", stack: true},
		{key: "precheck_unknown_response", label: "unknown (fail-open)", unit: "per_s", plot: "hashes per second", stack: true},
		{key: "precheck_failed_hashes", label: "failed request (fail-open)", unit: "per_s", plot: "hashes per second", stack: true},
		{key: "precheck_cancelled_hashes", label: "cancelled", unit: "per_s", plot: "hashes per second", stack: true},
		{key: "precheck_unsent_hashes", label: "unsent during pause (fail-open)", unit: "per_s", plot: "hashes per second"},
		{key: "precheck_requests", label: "requests", unit: "per_s", plot: "requests per second"},
		{key: "precheck_errors", alert: true, label: "failed requests", unit: "per_s", plot: "requests per second"},
		{key: "precheck_dropped", alert: true, label: "dropped (buffer full)", unit: "per_s", plot: "results per second"},
		{key: "precheck_buffer", label: "buffered results", unit: "count", plot: "buffer", kind: lineGauge},
	},
	"retrieval": {
		{key: "leech_started", label: "started", unit: "per_s", plot: "hashes per second"},
		{key: "retrieval_succeeded", label: "succeeded", unit: "per_s", plot: "hashes per second"},
		{key: "retrieval_exhausted", label: "exhausted", unit: "per_s", plot: "hashes per second"},
		{key: "retrieval_cancelled", label: "cancelled", unit: "per_s", plot: "hashes per second"},
		{key: "leech_busy", label: "dropped: leech limit", unit: "per_s", plot: "hashes per second"},
		{key: "leech_gate", alert: true, label: "dropped: queue full", unit: "per_s", plot: "hashes per second"},
		{key: "leech_joined", label: "peers joined", unit: "per_s", plot: "peers per second"},
		{key: "retrieval_failed_connection", label: "connection", unit: "per_s", plot: "attempt failures per second"},
		{key: "retrieval_failed_handshake", label: "handshake", unit: "per_s", plot: "attempt failures per second"},
		{key: "retrieval_failed_timeout", label: "timeout", unit: "per_s", plot: "attempt failures per second"},
		{key: "retrieval_failed_timeout_connect", label: "of which before connect", unit: "per_s", plot: "attempt failures per second"},
		{key: "retrieval_failed_protocol", label: "protocol", unit: "per_s", plot: "attempt failures per second"},
		{key: "leech_active", label: "active leeches", unit: "count", plot: "active leeches", kind: lineGauge},
		{key: "saturation", label: "mean against the current limit", unit: "ratio", plot: "saturation", kind: lineSaturation},
	},
	"queue": {
		{key: "enqueue_appended", label: "appended", unit: "per_s", plot: "records per second"},
		{key: "enqueue_duplicate", label: "duplicate", unit: "per_s", plot: "records per second"},
		{key: "enqueue_invalid", alert: true, label: "invalid", unit: "per_s", plot: "records per second"},
		{key: "enqueue_too_large", alert: true, label: "too large", unit: "per_s", plot: "records per second"},
		{key: "enqueue_errors", alert: true, label: "errors", unit: "per_s", plot: "records per second"},
		{key: "dropped_queue_full", alert: true, label: "dropped: queue full", unit: "per_s", plot: "records per second"},
		{key: "dropped_shutdown", alert: true, label: "dropped: shutdown", unit: "per_s", plot: "records per second"},
		{key: "queue_full_rejections", alert: true, label: "appends refused", unit: "per_s", plot: "records per second"},
		{key: "queue_append_commits", label: "commits", unit: "per_s", plot: "SQLite operations per second"},
		{key: "queue_checkpoint_runs", label: "checkpoints", unit: "per_s", plot: "SQLite operations per second"},
		{key: "queue_checkpoint_incomplete", label: "incomplete checkpoints", unit: "per_s", plot: "SQLite operations per second"},
		{key: "queue_checkpoint_failures", alert: true, label: "failed checkpoints", unit: "per_s", plot: "SQLite operations per second"},
		{key: "queue_append_commit_ms", label: "commit time", unit: "ms_per_s", plot: "commit time"},
		{key: "queue_records", label: "queued", unit: "count", plot: "records", kind: lineGauge},
		{key: "quarantine_records", label: "quarantined", unit: "count", plot: "records", kind: lineGauge},
		{key: "queue_bytes", label: "queued", unit: "bytes", plot: "bytes", kind: lineGauge},
		{key: "quarantine_bytes", label: "quarantined", unit: "bytes", plot: "bytes", kind: lineGauge},
		{key: "queue_wal_bytes", label: "WAL file", unit: "bytes", plot: "bytes", kind: lineGauge},
		{key: "fill", label: "queue and quarantine against the current limit", unit: "ratio", plot: "fill", kind: lineFill},
	},
	"delivery": {
		{key: "send_acked", label: "acknowledged", unit: "per_s", plot: "records per second"},
		{key: "send_quarantined", label: "quarantined", unit: "per_s", plot: "records per second"},
		{key: "send_batches", label: "requests", unit: "per_s", plot: "requests per second"},
		{key: "send_retryable", alert: true, label: "retryable failures", unit: "per_s", plot: "requests per second"},
		{key: "send_ambiguous", alert: true, label: "ambiguous", unit: "per_s", plot: "requests per second"},
		{key: "send_unauthorized", alert: true, label: "unauthorized", unit: "per_s", plot: "requests per second"},
		{key: "send_unrecognised", alert: true, label: "unrecognised rejections", unit: "per_s", plot: "requests per second"},
		{key: "send_guard_trips", alert: true, label: "guard trips", unit: "per_s", plot: "requests per second"},
		{key: "send_bisections", label: "bisections", unit: "per_s", plot: "requests per second"},
		{key: "delivery_oldest_age_s", label: "oldest queued record", unit: "s", plot: "age", kind: lineGauge},
		{key: "delivery_failing", alert: true, label: "share of samples in an outage", unit: "ratio", plot: "outage", kind: lineGauge},
	},
	"egress": {
		{key: "egress_refused_learned", label: "learned addresses", unit: "per_s", plot: "refused per second"},
		{key: "egress_refused_udp", label: "UDP sends", unit: "per_s", plot: "refused per second"},
		{key: "egress_refused_tcp", label: "TCP dials", unit: "per_s", plot: "refused per second"},
	},
	"runtime": {
		{key: "cpu", label: "CPU cores", unit: "cores", plot: "CPU", kind: lineCPU},
		{key: "gc_cycles", label: "GC cycles", unit: "per_s", plot: "GC cycles per second"},
		{key: "go_memory_bytes", label: "Go runtime", unit: "bytes", plot: "memory", kind: lineGauge},
		{key: "heap_live_bytes", label: "live heap", unit: "bytes", plot: "memory", kind: lineGauge},
		{key: "rss_bytes", label: "resident set", unit: "bytes", plot: "memory", kind: lineGauge},
		{key: "goroutines", label: "goroutines", unit: "count", plot: "goroutines and descriptors", kind: lineGauge},
		{key: "open_fds", label: "open descriptors", unit: "count", plot: "goroutines and descriptors", kind: lineGauge},
	},
	"telemetry": {
		{key: "reports", label: "stored reports", unit: "count", plot: "reports per bucket", kind: lineCount},
		{key: "gap_reports", label: "reports spanning a gap", unit: "count", plot: "reports per bucket", kind: lineCount},
		{key: "sessions_started", label: "sessions started", unit: "count", plot: "reports per bucket", kind: lineCount},
		{key: "telemetry_failed", alert: true, label: "failed sends", unit: "per_s", plot: "crawler side per second"},
		{key: "telemetry_paused_ticks", label: "paused ticks", unit: "per_s", plot: "crawler side per second"},
	},
}

// TelemetryGroups lists the chart groups in page order.
var TelemetryGroups = []string{"dht", "precheck", "retrieval", "queue", "delivery", "egress", "runtime", "telemetry"}

// sampled1Hz: the 1 Hz gauges whose sample density is checked.
func sampled1Hz(key string) bool {
	for _, g := range telemetry.Gauges {
		if g.Key == key {
			return g.Sampling == telemetry.Hz1
		}
	}
	return false
}

// parseTelemetryQuery validates the query and returns the range and its end.
func parseTelemetryQuery(q TelemetryQuery, now time.Time) (rangeSpec, time.Time, time.Time, error) {
	spec, ok := telemetryRanges[q.Range]
	if !ok || telemetryGroups[q.Group] == nil {
		return spec, time.Time{}, time.Time{}, ErrBadQuery
	}
	latest := now.Truncate(spec.step).Add(spec.step) // the end of the open bucket
	if q.End == "" {
		return spec, latest, latest, nil
	}
	end, err := time.Parse(time.RFC3339, q.End)
	if err != nil || end.Location() != time.UTC && !strings.HasSuffix(q.End, "Z") || !end.Truncate(spec.step).Equal(end) {
		return spec, time.Time{}, latest, ErrBadQuery
	}
	end = end.UTC()
	earliest := telemetryEpoch
	if spec.back > 0 {
		earliest = latest.Add(-spec.back)
	}
	if end.After(latest) || end.Before(earliest) {
		return spec, time.Time{}, latest, ErrPeriodOutOfRange
	}
	return spec, end, latest, nil
}

// TelemetrySeries returns one chart group of a crawler (cached 60 s per
// (crawler, group, range, end)). A malformed query is ErrBadQuery, an end
// outside the range's reach ErrPeriodOutOfRange. When the telemetry cannot be
// read, the last-known-good series of the query is returned marked stale, or
// else a *TelemetryUnavailableError; a series without observations is only
// ever the result of a successful read.
func (s *Service) TelemetrySeries(ctx context.Context, p access.Principal, q TelemetryQuery) (TelemetrySeries, Freshness, error) {
	if err := p.Check(); err != nil {
		return TelemetrySeries{}, Freshness{}, err
	}
	now := s.now().UTC()
	spec, end, latest, err := parseTelemetryQuery(q, now)
	if err != nil {
		return TelemetrySeries{}, Freshness{}, err
	}
	if q.End != "" {
		q.End = end.Format(time.RFC3339)
	}
	out, at, stale, err := s.telemetrySeries.get(ctx, q, func(ctx context.Context) (TelemetrySeries, error) {
		readFailed := func(err error) (TelemetrySeries, error) {
			return TelemetrySeries{}, &TelemetryUnavailableError{Detail: telemetryReadProblem, err: err}
		}
		ok, _, err := s.r.telemetryStatus(ctx)
		if err != nil {
			return readFailed(err)
		}
		if !ok {
			return TelemetrySeries{}, &TelemetryUnavailableError{Detail: telemetryNotReadableProblem}
		}
		start := end.Add(-time.Duration(spec.n) * spec.step)
		sr := TelemetrySeries{Query: q, Resolution: resolutionName(spec.step)}
		for i := 0; i < spec.n; i++ {
			sr.Buckets = append(sr.Buckets, start.Add(time.Duration(i)*spec.step))
		}
		rows, err := s.r.telemetryRows(ctx, spec.table, q.CrawlerID, q.Group, start, end)
		if err != nil {
			return readFailed(err)
		}
		cfg, err := scanLatest(s.r.db.QueryRow(ctx, `SELECT `+latestColumns+` FROM magnetico_stats.crawler_telemetry_latest WHERE crawler_id = $1`, q.CrawlerID))
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return readFailed(err)
		}
		buildTelemetrySeries(&sr, rows, cfg, end.Equal(latest))
		earliest := telemetryEpoch
		if spec.back > 0 {
			earliest = latest.Add(-spec.back)
		}
		span := time.Duration(spec.n) * spec.step
		if prev := end.Add(-span); !prev.Before(earliest) {
			sr.Previous = prev.Format(time.RFC3339)
		}
		if end.Before(latest) {
			sr.Next = minTime(end.Add(span), latest).Format(time.RFC3339)
		}
		return sr, nil
	})
	if err != nil {
		return TelemetrySeries{}, Freshness{}, err
	}
	return out, Freshness{FetchedAt: at, Stale: stale}, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// telemetryRow is one stored bucket, with only the columns of one group.
type telemetryRow struct {
	counterMs, reports, gapReports, sessions, saturated int64
	multi                                               bool
	v                                                   map[string]int64  // counters
	g                                                   map[string]gaugeV // gauges
}

type gaugeV struct {
	min, max *int64
	sum, n   int64
}

// groupColumns lists the counter and gauge keys a group reads.
func groupColumns(group string) (counters, gauges []string) {
	seen := map[string]bool{}
	add := func(list *[]string, k string) {
		if !seen[k] {
			seen[k] = true
			*list = append(*list, k)
		}
	}
	for _, l := range telemetryGroups[group] {
		switch l.kind {
		case lineRate:
			add(&counters, l.key)
		case lineGauge:
			add(&gauges, l.key)
		case lineCPU:
			add(&counters, "cpu_ms")
		case lineSaturation:
			add(&gauges, "leech_active")
		case lineFill:
			add(&gauges, "queue_bytes")
			add(&gauges, "quarantine_bytes")
		}
	}
	return counters, gauges
}

func (r *Reader) telemetryRows(ctx context.Context, table, crawler, group string, start, end time.Time) (map[time.Time]*telemetryRow, error) {
	counters, gauges := groupColumns(group)
	cols := []string{"bucket_start", "counter_ms", "reports", "gap_reports", "sessions_started", "saturated", "multi_session"}
	cols = append(cols, counters...)
	for _, g := range gauges {
		cols = append(cols, g+"_min", g+"_max", g+"_sum", g+"_n")
	}
	rows, err := r.db.Query(ctx, `SELECT `+strings.Join(cols, ", ")+` FROM magnetico_stats.`+table+`
WHERE crawler_id = $1 AND bucket_start >= $2 AND bucket_start < $3 ORDER BY bucket_start`, crawler, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[time.Time]*telemetryRow{}
	for rows.Next() {
		var b time.Time
		row := &telemetryRow{v: map[string]int64{}, g: map[string]gaugeV{}}
		dest := []any{&b, &row.counterMs, &row.reports, &row.gapReports, &row.sessions, &row.saturated, &row.multi}
		cv := make([]int64, len(counters))
		for i := range cv {
			dest = append(dest, &cv[i])
		}
		gv := make([]gaugeV, len(gauges))
		for i := range gv {
			dest = append(dest, &gv[i].min, &gv[i].max, &gv[i].sum, &gv[i].n)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for i, k := range counters {
			row.v[k] = cv[i]
		}
		for i, k := range gauges {
			row.g[k] = gv[i]
		}
		out[b.UTC()] = row
	}
	return out, rows.Err()
}

func fptr(v float64) *float64 { return &v }

func iptr(v int64) *int64 { return &v }

// buildTelemetrySeries computes the lines and notes. A bucket without a row is
// a gap; rates are Σdelta ÷ Σcounter_ms; a multi-session bucket keeps its
// counts and suppresses rates and gauges; derived ratios use the current
// limit of the latest snapshot (cfg, nil when unknown).
func buildTelemetrySeries(sr *TelemetrySeries, rows map[time.Time]*telemetryRow, cfg *TelemetryLatest, endIsLatest bool) {
	n := len(sr.Buckets)
	sr.Open = make([]bool, n)
	sr.Notes = make([][]string, n)
	if endIsLatest && n > 0 {
		sr.Open[n-1] = true
	}
	specs := telemetryGroups[sr.Query.Group]
	for _, sp := range specs {
		l := TelemetryLine{Key: sp.key, Label: sp.label, Unit: sp.unit, Group: sp.plot, Stack: sp.stack, Alert: sp.alert,
			Values: make([]*float64, n)}
		if sp.kind == lineRate || sp.kind == lineCount {
			l.Counts = make([]*int64, n)
		}
		if sp.kind == lineGauge {
			l.Min, l.Max = make([]*int64, n), make([]*int64, n)
		}
		for i, b := range sr.Buckets {
			row := rows[b]
			if row == nil {
				continue
			}
			ok := !row.multi
			switch sp.kind {
			case lineRate:
				c := row.v[sp.key]
				l.Counts[i] = iptr(c)
				if ok && row.counterMs > 0 {
					l.Values[i] = fptr(float64(c) / (float64(row.counterMs) / 1000))
				}
			case lineCount:
				c := map[string]int64{"reports": row.reports, "gap_reports": row.gapReports, "sessions_started": row.sessions}[sp.key]
				l.Counts[i] = iptr(c)
				l.Values[i] = fptr(float64(c))
			case lineGauge:
				g := row.g[sp.key]
				if g.n > 0 && ok {
					l.Values[i] = fptr(float64(g.sum) / float64(g.n))
					l.Min[i], l.Max[i] = g.min, g.max
				}
			case lineCPU:
				if ok && row.counterMs > 0 {
					l.Values[i] = fptr(float64(row.v["cpu_ms"]) / float64(row.counterMs))
				}
			case lineSaturation:
				g := row.g["leech_active"]
				if limit := configValue(cfg, "leech_max_active"); ok && g.n > 0 && limit > 0 {
					l.Values[i] = fptr(float64(g.sum) / float64(g.n) / float64(limit))
				}
			case lineFill:
				q, qq := row.g["queue_bytes"], row.g["quarantine_bytes"]
				if limit := configValue(cfg, "queue_max_bytes"); ok && q.n > 0 && qq.n > 0 && limit > 0 {
					l.Values[i] = fptr((float64(q.sum)/float64(q.n) + float64(qq.sum)/float64(qq.n)) / float64(limit))
				}
			}
		}
		sr.Lines = append(sr.Lines, l)
	}
	// Notes per bucket.
	_, gauges := groupColumns(sr.Query.Group)
	for i, b := range sr.Buckets {
		var notes []string
		if sr.Open[i] {
			notes = append(notes, "open")
		}
		if row := rows[b]; row != nil {
			if row.gapReports > 0 {
				notes = append(notes, "spans_gap")
			}
			if row.sessions > 0 {
				notes = append(notes, "session_started")
			}
			if row.multi {
				notes = append(notes, "multiple_sessions")
			}
			for _, g := range gauges {
				if !sampled1Hz(g) {
					continue
				}
				gv := row.g[g]
				if gv.n == 0 || row.counterMs > 0 && float64(gv.n)/(float64(row.counterMs)/1000) < 0.9 {
					notes = append(notes, "sparse_samples")
					break
				}
			}
			if row.saturated > 0 {
				notes = append(notes, "saturated")
			}
		}
		if len(notes) > 0 {
			sr.Notes[i] = notes
		}
	}
}

func configValue(l *TelemetryLatest, key string) int64 {
	if l == nil {
		return 0
	}
	return l.Config[telemetry.ConfigIndex(key)]
}

// TelemetrySummary is the telemetry of one crawler in the list.
type TelemetrySummary struct {
	State     TelemetryState
	Age       time.Duration
	IntervalS int64
	Version   string
}

// telemetrySummaries reads the list columns for a page of crawlers.
func (r *Reader) telemetrySummaries(ctx context.Context, ids []string) (map[string]TelemetrySummary, bool, error) {
	ok, _, err := r.telemetryStatus(ctx)
	if err != nil || !ok || len(ids) == 0 {
		return nil, ok, err
	}
	rows, err := r.db.Query(ctx, `SELECT crawler_id::text, EXTRACT(EPOCH FROM now() - last_report_at), ended, config_telemetry_interval_s, build_version
FROM magnetico_stats.crawler_telemetry_latest WHERE crawler_id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	out := map[string]TelemetrySummary{}
	for rows.Next() {
		var id, version string
		var age float64
		var ended bool
		var interval int64
		if err := rows.Scan(&id, &age, &ended, &interval, &version); err != nil {
			return nil, true, err
		}
		l := &TelemetryLatest{Age: ageSeconds(age), Ended: ended, IntervalS: interval}
		out[id] = TelemetrySummary{State: ClassifyTelemetry(l), Age: l.Age, IntervalS: interval, Version: version}
	}
	return out, true, rows.Err()
}

// classifyAged re-evaluates a summary's state after its age grew.
func classifyAged(t TelemetrySummary) TelemetryState {
	return ClassifyTelemetry(&TelemetryLatest{Age: t.Age, Ended: t.State == TelemetryStopped, IntervalS: t.IntervalS})
}
