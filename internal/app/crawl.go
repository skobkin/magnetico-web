package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/skobkin/magnetico-web/codec"
	"github.com/skobkin/magnetico-web/dht"
	"github.com/skobkin/magnetico-web/dht/mainline"
	"github.com/skobkin/magnetico-web/internal/buildinfo"
	"github.com/skobkin/magnetico-web/internal/crawler"
	crawltelemetry "github.com/skobkin/magnetico-web/internal/crawler/telemetry"
	"github.com/skobkin/magnetico-web/internal/crawlqueue"
	"github.com/skobkin/magnetico-web/internal/netpolicy"
	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/metadata"
	"github.com/skobkin/magnetico-web/opflags"
	"github.com/skobkin/magnetico-web/persistence"
	"github.com/skobkin/magnetico-web/stats"
)

// invalidMetadataWarnInterval spaces out the dropped-record warnings: a
// hostile swarm can produce invalid records far faster than they are worth
// logging.
const invalidMetadataWarnInterval = time.Hour

// invalidRecords handles rejected metadata records for one crawler process.
type invalidRecords struct {
	log     *crawler.Logger
	mu      sync.Mutex
	lastSec int64
}

// warn writes a throttled warning (at level warn) for a dropped record. The
// detail is controlled text only; no file paths, infohashes or error chains.
func (r *invalidRecords) warn(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().Unix()
	if r.lastSec != 0 && now-r.lastSec < int64(invalidMetadataWarnInterval/time.Second) {
		return
	}
	r.lastSec = now
	r.log.Warnf("dropping an invalid metadata record: %s", controlledErrorDetail(err))
}

// drop handles a rejected metadata record: the throttled warning plus the
// per-cause metric (the UTF-8/NUL bucket keeps its dedicated counter). Used
// for every ErrInvalidMetadata drop, whether the record was rejected at the
// conversion boundary or by AddTorrent; it is never a database failure. The
// metric is counted whatever the log level.
func (r *invalidRecords) drop(err error) {
	r.warn(err)
	if errors.Is(err, persistence.ErrInvalidTextEncoding) {
		stats.GetInstance().IncNonUTF8()
	} else {
		stats.GetInstance().IncInvalidMetadata()
	}
}

// runCrawl runs the crawler and exits non-zero when the shutdown could not
// complete safely (see crawler.ErrShutdownIncomplete) or the local queue
// failed. Deferred cleanup runs inside crawl, before the exit.
func runCrawl(opFlags *opflags.CrawlOptions) {
	if opFlags.Subcommand == "check-queue" {
		os.Exit(runCrawlCheckQueue(&opFlags.CheckQueue))
	}
	if code := crawl(opFlags); code != 0 {
		os.Exit(code)
	}
}

// runCrawlCheckQueue implements `magnetico crawl check-queue`.
func runCrawlCheckQueue(o *opflags.CheckQueueOptions) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rep, err := crawlqueue.Check(ctx, o.QueueDir, o.Full)
	if err != nil {
		log.Printf("check-queue: %v", err)
		return 2
	}
	fmt.Printf("%+v\n", rep)
	if !rep.OK() {
		log.Printf("check-queue: the queue database did not pass the integrity check; committed data is never repaired automatically")
		return 1
	}
	return 0
}

// crawl is the delivery pipeline: DHT → precheck → bounded metadata
// retrieval → durable SQLite queue → authenticated HTTP sender → ingest. It
// has no PostgreSQL dependency. SIGINT/SIGTERM stops the DHT, then shuts the
// pipeline down in its documented order, each stage bounded by a grace period.
//
// Every operational line goes through logger and obeys the configured level.
// Written unconditionally with log.Printf, whatever the level (documented in
// docs/crawler.md §7): lifecycle lines (started, shutting down, the final
// summary), the allow-non-global-addrs startup notice, and errors that end the
// process (startup failures, a failed local queue, an incomplete shutdown).
// Level error is the highest, so routing those through logger.Errorf would not
// filter them either; dht/mainline's failure to bind its socket is fatal.
func crawl(opFlags *opflags.CrawlOptions) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	level, err := crawler.ParseLevel(opFlags.LogLevel)
	if err != nil {
		log.Printf("%v", err)
		return 1
	}
	logger := crawler.NewLogger(level, log.Printf)

	if opFlags.PyroscopeURL != "" {
		profiler, err := stats.InitPyroscope(opFlags.PyroscopeURL)
		if err != nil {
			log.Printf("could not start pyroscope %s\n", err.Error())
			return 1
		}
		defer func() {
			if err := profiler.Stop(); err != nil {
				logger.Warnf("Could not stop pyroscope! %s", err.Error())
			}
		}()
	}

	queue, err := crawlqueue.Open(crawlqueue.Options{
		Dir:      opFlags.QueueDir,
		MaxBytes: opFlags.QueueMaxBytes,
		Logf:     logger.Warnf,
	})
	if err != nil {
		log.Printf("could not open the local queue in %s: %v", opFlags.QueueDir, err)
		return 1
	}
	client, err := crawler.NewClient(opFlags.IngestURL, opFlags.IngestToken, nil)
	if err != nil {
		_ = queue.CloseWithin(crawler.QueueCloseGrace)
		log.Printf("%v", err)
		return 1
	}

	// One egress policy for the DHT and the metadata sink: it refuses
	// destinations that are not globally reachable (and the operator's deny
	// list) wherever an address is learned or contacted. The ingest client
	// above is not subject to it.
	policy := netpolicy.New(netpolicy.Options{
		Allow:          netpolicy.PrefixesFromIPNets(opFlags.FilterNodesIpNets),
		Deny:           opFlags.DenyPrefixes,
		AllowNonGlobal: opFlags.AllowNonGlobalAddrs,
	})
	if policy.AllowNonGlobal() && !policy.AllowlistMode() {
		log.Print("WARNING: allow-non-global-addrs is set: the crawler also contacts private, reserved and other " +
			"non-globally-reachable addresses. On a public host this traffic is commonly reported as port scanning.")
	}

	mainline.DefaultThrottleRate = int(opFlags.MaxRPS)
	trawlingManager := dht.NewManager(
		opFlags.IndexerAddrs,
		opFlags.IndexerMaxNeighbors,
		opFlags.BootstrappingNodes,
		policy,
		logger.Warnf,
	)
	sink := metadata.NewSinkWithOptions(metadata.SinkOptions{
		Deadline:        time.Duration(opFlags.LeechDeadline) * time.Second,
		MaxPeersPerHash: int(opFlags.LeechMaxN),
		MaxActive:       int(opFlags.LeechMaxActive),
		Policy:          policy,
		Observe:         crawler.RetrievalObserver(logger),
		Warnf:           logger.Warnf,
	})
	invalid := &invalidRecords{log: logger}
	pipeline := crawler.New(crawler.Config{
		Queue: queue, Client: client, Sink: sink, Limits: codec.DefaultLimits(),
		Log: logger, OnInvalid: invalid.drop,
	})
	pipeline.Start()
	// Telemetry reports to ingest while the pipeline runs and stops after it
	// (docs/specs/crawler-telemetry-v1.md §7); it never blocks either.
	bi := buildinfo.Info()
	reporter := crawltelemetry.New(crawltelemetry.Sources{
		Counters: &pipeline.Counters, Pipeline: pipeline, Queue: queue, Sink: sink, DHT: trawlingManager, Egress: policy,
	}, crawltelemetry.Options{
		Interval: opFlags.TelemetryInterval, Disabled: opFlags.TelemetryDisabled, Send: client, Log: logger,
		Build:  crawltelemetry.BuildOf(bi.Version, bi.Commit, bi.GoVersion, bi.OS, bi.Arch),
		Config: telemetryConfig(opFlags),
	})
	reporter.Start()
	log.Printf("crawler started: delivering to %s, local queue %s (limit %d bytes), %d active leeches at most, log level %s, summary every %s",
		redactDatabaseURL(opFlags.IngestURL), opFlags.QueueDir, opFlags.QueueMaxBytes, opFlags.LeechMaxActive,
		opFlags.LogLevel, opFlags.SummaryInterval)

	summary := time.NewTicker(opFlags.SummaryInterval)
	defer summary.Stop()

	exitCode := 0
	// The Event Loop: it only hands results over (never blocks on I/O).
	for stopped := false; !stopped; {
		select {
		case <-ctx.Done():
			stopped = true

		case <-queue.Failed():
			log.Printf("the local queue failed (%v); committed records stay on disk. Shutting down.", queue.Err())
			exitCode = 1
			stopped = true

		case <-summary.C:
			logger.Infof("%s", pipeline.Summary()+" | "+policy.Summary())

		case result, ok := <-trawlingManager.Output():
			if !ok {
				continue
			}
			pipeline.Offer(result)
		}
	}

	trawlingManager.Terminate()
	log.Print("shutting down: stopping the pipeline")
	if err := pipeline.Stop(); err != nil {
		log.Printf("shutdown incomplete: %v", err)
		exitCode = 3
	}
	// A final report marks a graceful shutdown ("stopped" on the crawler
	// page); a crawler that stops because its queue failed, or whose
	// shutdown is incomplete, sends none and shows as not reporting.
	reporter.Shutdown(exitCode == 0)
	log.Print(pipeline.Summary() + " | " + policy.Summary())
	return exitCode
}

// telemetryConfig is the effective non-secret configuration a telemetry
// report carries (crawler-telemetry-v1 §4.9): numbers, booleans and list
// counts only. URLs, tokens, paths, addresses and CIDR lists are never sent.
func telemetryConfig(o *opflags.CrawlOptions) [telemetry.NumConfig]int64 {
	var c [telemetry.NumConfig]int64
	capped := func(v uint64) int64 { return int64(min(v, uint64(telemetry.Cap))) }
	boolean := func(b bool) int64 {
		if b {
			return 1
		}
		return 0
	}
	nonEmpty := func(l []string) int64 {
		n := int64(0)
		for _, s := range l {
			if s != "" {
				n++
			}
		}
		return n
	}
	set := func(key string, v int64) { c[telemetry.ConfigIndex(key)] = v }
	set("telemetry_interval_s", int64(o.TelemetryInterval/time.Second))
	set("leech_max_active", capped(uint64(o.LeechMaxActive)))
	set("leech_deadline_s", capped(uint64(o.LeechDeadline)))
	set("leech_max_n", capped(uint64(o.LeechMaxN)))
	set("max_rps", capped(uint64(o.MaxRPS)))
	set("indexer_max_neighbors", capped(uint64(o.IndexerMaxNeighbors)))
	set("indexer_count", nonEmpty(o.IndexerAddrs))
	set("bootstrap_node_count", nonEmpty(o.BootstrappingNodes))
	set("filter_allowlist", boolean(len(o.FilterNodesIpNets) > 0))
	set("filter_cidr_count", int64(len(o.FilterNodesIpNets)))
	set("deny_cidr_count", int64(len(o.DenyPrefixes)))
	set("allow_non_global", boolean(o.AllowNonGlobalAddrs))
	set("queue_max_bytes", min(max(o.QueueMaxBytes, 1), telemetry.Cap))
	for i, l := range telemetry.LogLevels {
		if l == o.LogLevel {
			set("log_level", int64(i))
		}
	}
	set("summary_interval_s", int64(o.SummaryInterval/time.Second))
	set("pyroscope_enabled", boolean(o.PyroscopeURL != ""))
	return c
}
