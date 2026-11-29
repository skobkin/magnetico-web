// Package telemetry is the crawler telemetry report format v1
// (docs/specs/crawler-telemetry-v1.md): the metric inventory, the report
// struct, its strict decoder and encoder, the validation bounds and the
// saturating SQL addition that every stored sum uses.
//
// The package is shared by the crawler (which builds reports), ingest (which
// decodes, validates and stores them) and the statistics schema (whose
// telemetry tables are generated from the inventory). It has no dependency on
// either side.
//
// Privacy: the format carries counters, gauges, numeric or boolean
// configuration and five grammar-checked build strings. It has no field that
// could hold a payload, an info hash, a peer address, a URL, a path or a
// credential.
package telemetry

// Version is the only report format version this release reads and writes.
const Version = 1

// Cap is the saturation bound C = 2^62 of every stored non-negative integer:
// counters, deltas, sums, sample counts and sequence numbers.
const Cap int64 = 1 << 62

// GaugeMax bounds every gauge value (2^44; 16 TiB in bytes).
const GaugeMax int64 = 1 << 44

// MaxSamples is the most 1 Hz samples one report's accumulator keeps.
const MaxSamples int64 = 7200

// MaxUptimeMs bounds uptime_ms and interval_ms (10 years).
const MaxUptimeMs int64 = 315_576_000_000

// SentAtMin and SentAtMax bound sent_at: [2020-01-01, 2100-01-01) in Unix ms.
const (
	SentAtMin int64 = 1_577_836_800_000
	SentAtMax int64 = 4_102_444_800_000
)

// ClockSkewMax bounds the signed clock_skew_ms column.
const ClockSkewMax int64 = 2_600_000_000_000

// Group is a chart group of the administrative page.
type Group int

// The chart groups (spec §8.3).
const (
	GroupDHT Group = iota
	GroupPrecheck
	GroupRetrieval
	GroupQueue
	GroupDelivery
	GroupEgress
	GroupRuntime
	GroupTelemetry
	NumGroups
)

var groupNames = [NumGroups]string{"dht", "precheck", "retrieval", "queue", "delivery", "egress", "runtime", "telemetry"}

// Name is the group's identifier (the series route's group parameter).
func (g Group) Name() string { return groupNames[g] }

// GroupByName resolves a group identifier.
func GroupByName(s string) (Group, bool) {
	for g := Group(0); g < NumGroups; g++ {
		if groupNames[g] == s {
			return g, true
		}
	}
	return 0, false
}

// Sampling says when a gauge is sampled.
type Sampling int

const (
	// AtReport: sampled once when the report is built (n = 1).
	AtReport Sampling = iota
	// Hz1: sampled every second by the crawler's sampler goroutine.
	Hz1
)

// Metric describes one counter or gauge of the inventory.
type Metric struct {
	Key   string // report key and column name
	Group Group
	Unit  string // "count", "ms", "bytes", "s", "flag"
	// Gauges only.
	Sampling Sampling
	Optional bool // may be null when it cannot be measured
}

// Counters is the counter inventory in report and column order (spec §4).
var Counters = [...]Metric{
	// 4.1 DHT activity
	{Key: "dht_results", Group: GroupDHT, Unit: "count"},
	{Key: "dht_messages_received", Group: GroupDHT, Unit: "count"},
	{Key: "dht_messages_sent", Group: GroupDHT, Unit: "count"},
	{Key: "dht_udp_read_errors", Group: GroupDHT, Unit: "count"},
	{Key: "dht_udp_write_errors", Group: GroupDHT, Unit: "count"},
	{Key: "dht_bootstraps", Group: GroupDHT, Unit: "count"},
	{Key: "dht_rt_clearings", Group: GroupDHT, Unit: "count"},
	// 4.2 existence prechecks
	{Key: "precheck_batches", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_requests", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_hashes_sent", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_existing", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_missing", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_unknown_response", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_failed_hashes", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_cancelled_hashes", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_unsent_hashes", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_errors", Group: GroupPrecheck, Unit: "count"},
	{Key: "precheck_dropped", Group: GroupPrecheck, Unit: "count"},
	// 4.3 metadata retrieval
	{Key: "leech_started", Group: GroupRetrieval, Unit: "count"},
	{Key: "leech_joined", Group: GroupRetrieval, Unit: "count"},
	{Key: "leech_busy", Group: GroupRetrieval, Unit: "count"},
	{Key: "leech_gate", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_succeeded", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_exhausted", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_cancelled", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_failed_connection", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_failed_handshake", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_failed_timeout", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_failed_timeout_connect", Group: GroupRetrieval, Unit: "count"},
	{Key: "retrieval_failed_protocol", Group: GroupRetrieval, Unit: "count"},
	// 4.4 local delivery queue and quarantine
	{Key: "enqueue_appended", Group: GroupQueue, Unit: "count"},
	{Key: "enqueue_duplicate", Group: GroupQueue, Unit: "count"},
	{Key: "enqueue_invalid", Group: GroupQueue, Unit: "count"},
	{Key: "enqueue_too_large", Group: GroupQueue, Unit: "count"},
	{Key: "enqueue_errors", Group: GroupQueue, Unit: "count"},
	{Key: "dropped_queue_full", Group: GroupQueue, Unit: "count"},
	{Key: "dropped_shutdown", Group: GroupQueue, Unit: "count"},
	{Key: "queue_full_rejections", Group: GroupQueue, Unit: "count"},
	{Key: "queue_checkpoint_runs", Group: GroupQueue, Unit: "count"},
	{Key: "queue_checkpoint_incomplete", Group: GroupQueue, Unit: "count"},
	{Key: "queue_checkpoint_failures", Group: GroupQueue, Unit: "count"},
	{Key: "queue_append_commits", Group: GroupQueue, Unit: "count"},
	{Key: "queue_append_commit_ms", Group: GroupQueue, Unit: "ms"},
	// 4.5 delivery
	{Key: "send_batches", Group: GroupDelivery, Unit: "count"},
	{Key: "send_acked", Group: GroupDelivery, Unit: "count"},
	{Key: "send_quarantined", Group: GroupDelivery, Unit: "count"},
	{Key: "send_retryable", Group: GroupDelivery, Unit: "count"},
	{Key: "send_ambiguous", Group: GroupDelivery, Unit: "count"},
	{Key: "send_unauthorized", Group: GroupDelivery, Unit: "count"},
	{Key: "send_unrecognised", Group: GroupDelivery, Unit: "count"},
	{Key: "send_guard_trips", Group: GroupDelivery, Unit: "count"},
	{Key: "send_bisections", Group: GroupDelivery, Unit: "count"},
	// 4.6 egress filtering
	{Key: "egress_refused_learned", Group: GroupEgress, Unit: "count"},
	{Key: "egress_refused_udp", Group: GroupEgress, Unit: "count"},
	{Key: "egress_refused_tcp", Group: GroupEgress, Unit: "count"},
	// 4.7 runtime
	{Key: "cpu_ms", Group: GroupRuntime, Unit: "ms"},
	{Key: "gc_cycles", Group: GroupRuntime, Unit: "count"},
	// 4.8 telemetry self-observation
	{Key: "telemetry_failed", Group: GroupTelemetry, Unit: "count"},
	{Key: "telemetry_paused_ticks", Group: GroupTelemetry, Unit: "count"},
}

// NumCounters is the number of counters (59).
const NumCounters = len(Counters)

// Gauges is the gauge inventory in report and column order (spec §4).
var Gauges = [...]Metric{
	{Key: "dht_routing_table_nodes", Group: GroupDHT, Unit: "count", Sampling: AtReport},
	{Key: "precheck_buffer", Group: GroupPrecheck, Unit: "count", Sampling: Hz1},
	{Key: "leech_active", Group: GroupRetrieval, Unit: "count", Sampling: Hz1},
	{Key: "queue_records", Group: GroupQueue, Unit: "count", Sampling: AtReport},
	{Key: "queue_bytes", Group: GroupQueue, Unit: "bytes", Sampling: AtReport},
	{Key: "quarantine_records", Group: GroupQueue, Unit: "count", Sampling: AtReport},
	{Key: "quarantine_bytes", Group: GroupQueue, Unit: "bytes", Sampling: AtReport},
	{Key: "queue_wal_bytes", Group: GroupQueue, Unit: "bytes", Sampling: AtReport},
	{Key: "delivery_oldest_age_s", Group: GroupDelivery, Unit: "s", Sampling: AtReport, Optional: true},
	{Key: "delivery_failing", Group: GroupDelivery, Unit: "flag", Sampling: Hz1},
	{Key: "go_memory_bytes", Group: GroupRuntime, Unit: "bytes", Sampling: AtReport},
	{Key: "heap_live_bytes", Group: GroupRuntime, Unit: "bytes", Sampling: AtReport},
	{Key: "goroutines", Group: GroupRuntime, Unit: "count", Sampling: AtReport},
	{Key: "rss_bytes", Group: GroupRuntime, Unit: "bytes", Sampling: AtReport, Optional: true},
	{Key: "open_fds", Group: GroupRuntime, Unit: "count", Sampling: AtReport, Optional: true},
}

// NumGauges is the number of gauges (15).
const NumGauges = len(Gauges)

// Nullable reports whether the gauge may be sent as null: an optional gauge,
// or a 1 Hz gauge whose interval had no sample.
func (m Metric) Nullable() bool { return m.Optional || m.Sampling == Hz1 }

// ConfigKind is the JSON and column type of a configuration value.
type ConfigKind int

const (
	ConfigInt ConfigKind = iota
	ConfigBool
	// ConfigLogLevel is an integer code 0..3: debug, info, warn, error.
	ConfigLogLevel
)

// ConfigKey describes one effective non-secret configuration value (spec §4.9).
type ConfigKey struct {
	Key      string
	Kind     ConfigKind
	Min, Max int64 // bounds of an integer (booleans: 0..1)
}

// LogLevels are the log_level codes in order.
var LogLevels = [...]string{"debug", "info", "warn", "error"}

// Config is the configuration inventory in report and column order. The
// bounds are the crawler's own accepted ranges (opflags); an option opflags
// does not bound is bounded by Cap.
var Config = [...]ConfigKey{
	{Key: "telemetry_interval_s", Kind: ConfigInt, Min: 15, Max: 900},
	{Key: "leech_max_active", Kind: ConfigInt, Min: 1, Max: 4096},
	{Key: "leech_deadline_s", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "leech_max_n", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "max_rps", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "indexer_max_neighbors", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "indexer_count", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "bootstrap_node_count", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "filter_allowlist", Kind: ConfigBool, Min: 0, Max: 1},
	{Key: "filter_cidr_count", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "deny_cidr_count", Kind: ConfigInt, Min: 0, Max: Cap},
	{Key: "allow_non_global", Kind: ConfigBool, Min: 0, Max: 1},
	{Key: "queue_max_bytes", Kind: ConfigInt, Min: 1, Max: Cap},
	{Key: "log_level", Kind: ConfigLogLevel, Min: 0, Max: 3},
	{Key: "summary_interval_s", Kind: ConfigInt, Min: 10, Max: 86400},
	{Key: "pyroscope_enabled", Kind: ConfigBool, Min: 0, Max: 1},
}

// NumConfig is the number of configuration values (16).
const NumConfig = len(Config)

// ConfigIndex returns the index of a configuration key.
func ConfigIndex(key string) int {
	for i, c := range Config {
		if c.Key == key {
			return i
		}
	}
	panic("telemetry: unknown configuration key " + key)
}

// CounterIndex returns the index of a counter key.
func CounterIndex(key string) int {
	for i, c := range Counters {
		if c.Key == key {
			return i
		}
	}
	panic("telemetry: unknown counter " + key)
}

// GaugeIndex returns the index of a gauge key.
func GaugeIndex(key string) int {
	for i, g := range Gauges {
		if g.Key == key {
			return i
		}
	}
	panic("telemetry: unknown gauge " + key)
}

// The build grammars (spec §4.9). The same expressions are the SQL CHECKs of
// crawler_telemetry_latest (POSIX regular expressions with the same meaning).
const (
	BuildVersionPattern = `^[0-9A-Za-z][0-9A-Za-z.+_-]{0,63}$`
	BuildCommitPattern  = `^([0-9a-f]{7,40}|unknown)$`
	BuildGoPattern      = `^go[0-9][0-9a-z.+-]{0,31}$`
	BuildOSArchPattern  = `^[a-z0-9]{1,16}$`
)
