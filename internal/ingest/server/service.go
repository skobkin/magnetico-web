package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/buildinfo"
	"github.com/skobkin/magnetico-web/internal/ingest/cache"
	"github.com/skobkin/magnetico-web/internal/ingest/crawlerauth"
	"github.com/skobkin/magnetico-web/internal/ingest/crawlers"
	"github.com/skobkin/magnetico-web/internal/ingest/existence"
	"github.com/skobkin/magnetico-web/internal/ingest/pgqueue"
	queuemig "github.com/skobkin/magnetico-web/internal/ingest/pgqueue/migrations"
	"github.com/skobkin/magnetico-web/internal/ingest/stats"
	ingesttelemetry "github.com/skobkin/magnetico-web/internal/ingest/telemetry"
	statsmig "github.com/skobkin/magnetico-web/internal/opstats/migrations"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	"github.com/skobkin/magnetico-web/persistence"
	torrentmig "github.com/skobkin/magnetico-web/persistence/migrations"
)

// HTTP server limits (spec §5.5).
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 60 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 120 * time.Second
	maxHeaderBytes    = 16 << 10
	summaryInterval   = 5 * time.Minute
)

// Shutdown budgets (see Run). The documented guarantee is that Run returns
// within max(HTTPGrace, ConsumerGrace+AbortGrace) + HandlerGrace plus at most
// 5 s for the final summary: 28 s with the defaults, plus up to 7 s for the
// final statistics flush (5 s) and the closing of its connections (2 s) in the
// normal case where nothing had to be abandoned.
const (
	DefaultHTTPGrace     = 20 * time.Second
	DefaultConsumerGrace = 10 * time.Second
	DefaultAbortGrace    = 5 * time.Second
	DefaultHandlerGrace  = 3 * time.Second
)

// ErrCrawlerRegistry is returned when the crawler registry cannot be read at
// start (missing SELECT on magnetico_ingest.crawlers, or the database refuses).
var ErrCrawlerRegistry = errors.New(
	"ingest: cannot read magnetico_ingest.crawlers; the ingest role needs SELECT on it (see docs/container.md)")

// ErrShutdownIncomplete is returned by Run when a goroutine using the database
// pools could not be stopped within its budget. The pools were left open and
// the process must exit; interrupted work is reprocessed after the next start.
var ErrShutdownIncomplete = errors.New("ingest: shutdown incomplete; a stuck goroutine was abandoned")

type graces struct{ httpGrace, consumerGrace, abortGrace, handlerGrace time.Duration }

func (o Options) durations() graces {
	g := graces{o.HTTPGrace, o.ConsumerGrace, o.AbortGrace, o.HandlerGrace}
	if g.httpGrace <= 0 {
		g.httpGrace = DefaultHTTPGrace
	}
	if g.consumerGrace <= 0 {
		g.consumerGrace = DefaultConsumerGrace
	}
	if g.abortGrace <= 0 {
		g.abortGrace = DefaultAbortGrace
	}
	if g.handlerGrace <= 0 {
		g.handlerGrace = DefaultHandlerGrace
	}
	return g
}

// Options configures Run.
type Options struct {
	Listen           string
	DatabaseURL      string // the 0.8.0 store
	QueueDatabaseURL string // optional least-privilege DSN for magnetico_ingest (default DatabaseURL)

	QueueMaxBytes   int64
	CacheMaxBytes   int64
	CacheDisabled   bool
	AllowNonDurable bool

	// TrustedProxies are the reverse proxies whose X-Forwarded-For is believed
	// when recording a crawler's last address.
	TrustedProxies []netip.Prefix
	// StatsDisabled is the kill switch: no recorder is created and nothing is
	// collected. Authentication and admission never depend on statistics.
	StatsDisabled bool

	// SchemaAutoMigrate applies the pending schema migrations (and the
	// one-time RC2 adoption) of magneticod, magnetico_ingest and, when it
	// exists, magnetico_stats at startup. Off: a schema that is not up to date
	// stops ingest (statistics: disabled) with the manual command.
	SchemaAutoMigrate bool
	// SchemaLockTimeout and SchemaWait bound each migration transaction's
	// lock waits and the wait for the schema migration lock (zero: defaults).
	SchemaLockTimeout, SchemaWait time.Duration

	Logger *log.Logger
	// Ready, when set, receives the bound listen address once the service
	// accepts requests (tests use ":0").
	Ready func(addr net.Addr)

	// SummaryInterval overrides the counter-summary period (tests).
	SummaryInterval time.Duration

	// Shutdown budgets; zero selects the defaults above.
	HTTPGrace, ConsumerGrace, AbortGrace, HandlerGrace time.Duration

	// statsWriter, set by tests only, adjusts the statistics writer's options.
	statsWriter func(*stats.WriterOptions)

	// consumerStore, set by tests only, wraps the consumer's store.
	consumerStore func(real pgqueue.Store) pgqueue.Store

	// beforeSchemaMigration, set by tests only, runs between the unlocked
	// incomplete-import check and the schema migration.
	beforeSchemaMigration func()

	// telemetryHousekeeping, set by tests only, overrides the housekeeping period.
	telemetryHousekeeping time.Duration

	// housekeepingRun, set by tests only, replaces the telemetry housekeeping
	// loop (it receives the loop's context).
	housekeepingRun func(ctx context.Context, real func(context.Context))
}

// migrateSchemas is the schema step of the startup (plan §10), before
// anything depends on the schemas: the incomplete-import refusal (checked
// again under MigrationRun before magneticod is changed), then the
// schema migration of the owned schemas in their fixed order — magneticod and
// magnetico_ingest (mandatory: a failure stops ingest), then magnetico_stats
// when it exists (optional: a failure disables statistics and ingestion
// continues, D7). All of them run with the store DSN (the owning role); an
// absent schema is left to the checks that follow, which name its
// initialisation command.
func migrateSchemas(ctx context.Context, o Options, lg *log.Logger) error {
	pool, err := pgxpool.New(ctx, o.DatabaseURL)
	if err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	err = pgqueue.CheckImportComplete(ctx, pool)
	pool.Close()
	if err != nil {
		return err
	}
	if o.beforeSchemaMigration != nil {
		o.beforeSchemaMigration()
	}
	opts := schemamig.Options{
		AppVersion: buildinfo.Info().Version, VerifyOnly: !o.SchemaAutoMigrate, Log: lg,
		LockTimeout: o.SchemaLockTimeout, Wait: o.SchemaWait,
		// The check above holds no lock: an import may start before the
		// runner takes MigrationRun. Rechecked under MigrationRun, before
		// magneticod is changed. (The manual `migrate schema up` does not
		// check: an explicit upgrade between an interrupted import and its
		// resume stays possible.)
		RunLockedCheck: func(ctx context.Context, q schemamig.Querier) error {
			return pgqueue.CheckImportComplete(ctx, q)
		},
	}
	if opts.Wait <= 0 {
		opts.Wait = schemamig.DefaultServiceWait
	}
	if _, err := schemamig.Migrate(ctx, o.DatabaseURL, []*schemamig.Set{torrentmig.Set(), queuemig.Set()}, opts); err != nil &&
		!errors.Is(err, schemamig.ErrSchemaAbsent) {
		return fmt.Errorf("schema migration: %w", err)
	}
	if _, err := schemamig.Migrate(ctx, o.DatabaseURL, []*schemamig.Set{statsmig.Set()}, opts); err != nil &&
		!errors.Is(err, schemamig.ErrSchemaAbsent) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		detail, ok := schemamig.Controlled(err)
		if !ok {
			detail = fmt.Sprintf("%T", err)
		}
		lg.Printf("schema migration magnetico_stats: %s; statistics disabled, ingestion continues", detail)
	}
	return nil
}

// Run opens the store and queue, starts the consumer and the HTTP server and
// blocks until ctx is cancelled. Shutdown is bounded (see the Default*Grace
// constants and the end of this function): the consumer finishes or is
// interrupted at its current record while the HTTP server drains, and the
// pools are closed only if nothing that uses them had to be abandoned. It
// returns nil on a clean shutdown and ErrShutdownIncomplete otherwise.
func Run(ctx context.Context, o Options) error {
	lg := o.Logger
	if lg == nil {
		lg = log.Default()
	}

	// abandoned is set when a goroutine that uses the pools could not be
	// stopped within its shutdown budget. Closing a pool with a connection
	// still checked out blocks forever and would yank it from under the stuck
	// goroutine, so in that case the pools are left to process exit.
	var abandoned atomic.Bool

	if err := migrateSchemas(ctx, o, lg); err != nil {
		return err
	}

	store, err := persistence.MakeDatabase(ctx, o.DatabaseURL)
	if err != nil {
		return fmt.Errorf("opening the database: %w", err)
	}
	defer func() {
		if !abandoned.Load() {
			_ = store.Close()
		}
	}()

	queueDSN := o.QueueDatabaseURL
	if queueDSN == "" {
		queueDSN = o.DatabaseURL
	}
	q, err := pgqueue.Open(ctx, queueDSN, pgqueue.Options{
		MaxBytes: o.QueueMaxBytes, AllowNonDurable: o.AllowNonDurable,
	})
	if err != nil {
		return fmt.Errorf("opening the ingest queue: %w", err)
	}
	defer func() {
		if !abandoned.Load() {
			q.Close()
		}
	}()

	// Authentication reads the crawler registry through its own small pool: at
	// most MaxActiveLookups queries are ever in flight.
	authCfg, err := pgxpool.ParseConfig(queueDSN)
	if err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	authCfg.MaxConns = crawlerauth.MaxActiveLookups
	authPool, err := pgxpool.NewWithConfig(ctx, authCfg)
	if err != nil {
		return fmt.Errorf("%w: %w", persistence.ErrStorageIO, err)
	}
	defer func() {
		if !abandoned.Load() {
			authPool.Close()
		}
	}()
	var registered, enabled int64
	if err := authPool.QueryRow(ctx,
		`SELECT count(*), count(*) FILTER (WHERE enabled) FROM magnetico_ingest.crawlers`).Scan(&registered, &enabled); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42501" { // insufficient_privilege: the one cause the message names
			return ErrCrawlerRegistry
		}
		return errors.New("ingest: reading the crawler registry at start-up failed (a database error or timeout); start again once PostgreSQL answers")
	}
	if enabled == 0 {
		lg.Printf("WARNING: no enabled crawler is registered (%d registered); every request is refused with 401 "+
			"until one is added with `magnetico ingest crawler add <name>`", registered)
	}
	var rec *stats.Recorder
	if !o.StatsDisabled {
		rec = stats.New(nil)
	}
	authOpt := crawlerauth.Options{Logger: lg}
	if rec != nil {
		authOpt.Observer = rec
	}
	auth := crawlerauth.New(crawlers.New(authPool), authOpt)

	if st, err := q.Stats(ctx); err == nil {
		lg.Printf("ingest queue: %d pending (%d bytes), %d quarantined (%d bytes)",
			st.QueueRows, st.QueueBytes, st.QuarantineRows, st.QuarantineBytes)
		if !st.UsageConsistent() {
			lg.Printf("WARNING: magnetico_ingest.usage.used_bytes (%d) differs from the table sums (%d); "+
				"admissions keep using used_bytes", st.UsedBytes, st.QueueBytes+st.QuarantineBytes)
		}
	}
	lg.Printf("note: records ingested from now on are not covered by earlier migration verification verdicts")

	var c cache.ExistenceCache = &cache.Disabled{}
	if !o.CacheDisabled {
		c = cache.New(cache.Options{MaxBytes: o.CacheMaxBytes})
	}
	exist := existence.New(store, c, existence.Options{})
	var consumerStore pgqueue.Store = store
	if o.consumerStore != nil {
		consumerStore = o.consumerStore(store)
	}
	consumerOpt := pgqueue.ConsumerOptions{OnStored: exist.MarkExisting}
	if rec != nil {
		consumerOpt.Observer = rec
	}
	consumer := pgqueue.NewConsumer(q, consumerStore, consumerOpt)

	// Crawler telemetry: its own pools (2 + 1 connections) and housekeeping,
	// disabled with the statistics by the kill switch (crawler-telemetry-v1
	// §6.8). Its readiness never depends on the statistics writer's.
	cfg := Config{
		Auth: auth, Queue: q, Exist: exist, OnAdmitted: consumer.Wake, Logger: lg,
		Stats: rec, TrustedProxies: o.TrustedProxies, TelemetryLimiter: ingesttelemetry.NewLimiter(nil),
	}
	var tstore *ingesttelemetry.Store
	if !o.StatsDisabled {
		tstore, err = ingesttelemetry.New(ingesttelemetry.Options{DSN: queueDSN, Logger: lg, HousekeepingEvery: o.telemetryHousekeeping})
		if err != nil {
			return err
		}
		cfg.Telemetry = tstore
	}
	srv, err := New(cfg)
	if err != nil {
		if tstore != nil {
			tstore.Close()
		}
		return err
	}
	housekeepingDone := make(chan struct{})
	housekeepingCtx, stopHousekeeping := context.WithCancel(context.WithoutCancel(ctx))
	defer stopHousekeeping()
	if tstore != nil {
		run := tstore.RunHousekeeping
		if o.housekeepingRun != nil {
			run = func(ctx context.Context) { o.housekeepingRun(ctx, tstore.RunHousekeeping) }
		}
		go func() { defer close(housekeepingDone); run(housekeepingCtx) }()
		defer func() {
			if !abandoned.Load() {
				tstore.Close()
			}
		}()
	} else {
		close(housekeepingDone)
	}

	ln, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", o.Listen, err)
	}
	// Requests in flight are counted so shutdown can tell when no handler can
	// still be using the pools.
	var inflight atomic.Int64
	handler := srv.Handler()
	httpSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inflight.Add(1)
			defer inflight.Add(-1)
			handler.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          lg,
	}

	// Statistics: a recorder (already feeding the handlers and the consumer) and a
	// writer that persists it. A failing statistics database never reaches
	// admission or authentication; the writer retries and logs.
	var writer *stats.Writer
	writerDone := make(chan struct{})
	writerCtx, stopWriter := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWriter()
	if rec != nil {
		wopt := stats.WriterOptions{DSN: queueDSN, QuotaMaxBytes: o.QueueMaxBytes, Logger: lg}
		if o.statsWriter != nil {
			o.statsWriter(&wopt)
		}
		w, werr := stats.NewWriter(rec, consumer, wopt)
		if werr != nil {
			lg.Printf("WARNING: statistics are disabled: %v", werr)
		} else {
			writer = w
		}
	}
	if writer != nil {
		go func() { defer close(writerDone); writer.Run(writerCtx) }()
	} else {
		close(writerDone)
	}

	// Cancelling consumerCtx asks the consumer to stop after its current
	// record; consumer.Abort() interrupts that record (see shutdown below).
	consumerCtx, stopConsumer := context.WithCancel(context.WithoutCancel(ctx))
	consumerDone := make(chan struct{})
	summaryDone := make(chan struct{})
	go func() { defer close(consumerDone); _ = consumer.Run(consumerCtx) }()
	go func() {
		defer close(summaryDone)
		interval := o.SummaryInterval
		if interval <= 0 {
			interval = summaryInterval
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-consumerCtx.Done():
				return
			case <-t.C:
				logSummary(lg, srv, auth, exist, consumer, q)
			}
		}
	}()

	serveErr := make(chan error, 1)
	go func() { serveErr <- httpSrv.Serve(ln) }()
	lg.Printf("ingest listening on %s", ln.Addr())
	if o.Ready != nil {
		o.Ready(ln.Addr())
	}

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = fmt.Errorf("http server: %w", err)
		}
	}

	// Bounded shutdown. The consumer and the HTTP server stop concurrently:
	//   - the consumer finishes the record it is on (ConsumerGrace), then that
	//     record is interrupted (Abort) and given AbortGrace to return;
	//   - the HTTP server drains in-flight requests for HTTPGrace, then drops
	//     their connections, which cancels the request contexts;
	//   - finally handlers get HandlerGrace to return.
	// Anything still running after its budget is abandoned and the pools are
	// not closed (see abandoned); the interrupted work is idempotent and is
	// redone by the next start. The worst case is
	// max(HTTPGrace, ConsumerGrace+AbortGrace) + HandlerGrace + the summary.
	// Telemetry housekeeping is stopped at the same time (its statements are
	// cancelled) and must be done by the end of the handlers' budget, so it
	// adds nothing to that worst case.
	stopConsumer()
	stopHousekeeping()
	httpDone := make(chan struct{})
	go func() { //nolint:gosec // G118: the shutdown budget needs a fresh context; the serving context is already cancelled
		defer close(httpDone)
		sctx, cancel := context.WithTimeout(context.Background(), o.durations().httpGrace)
		defer cancel()
		if err := httpSrv.Shutdown(sctx); err != nil {
			_ = httpSrv.Close()
		}
	}()

	d := o.durations()
	var stuck []string
	select {
	case <-consumerDone:
	case <-time.After(d.consumerGrace):
		lg.Printf("shutdown: the consumer did not finish its record in %s; interrupting it", d.consumerGrace)
		consumer.Abort()
		select {
		case <-consumerDone:
		case <-time.After(d.abortGrace):
			stuck = append(stuck, "queue consumer")
		}
	}
	<-httpDone
	handlersDone := time.Now().Add(d.handlerGrace)
	for inflight.Load() > 0 && time.Now().Before(handlersDone) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := inflight.Load(); n > 0 {
		stuck = append(stuck, fmt.Sprintf("%d HTTP request handler(s)", n))
	}
	// Housekeeping that has returned is never reported as stuck: it is checked
	// first, because once handlersDone has passed an expired timer would be
	// ready too and select would pick between the two at random.
	select {
	case <-housekeepingDone:
	default:
		if wait := time.Until(handlersDone); wait <= 0 {
			stuck = append(stuck, "telemetry housekeeping")
		} else {
			t := time.NewTimer(wait)
			select {
			case <-housekeepingDone:
			case <-t.C:
				stuck = append(stuck, "telemetry housekeeping")
			}
			t.Stop()
		}
	}
	<-summaryDone

	// Every handler has returned, so everything is recorded: stop the statistics
	// goroutines and make one last bounded flush before the pools close.
	stopWriter()
	<-writerDone
	if writer != nil && len(stuck) == 0 {
		fctx, fcancel := context.WithTimeout(context.Background(), 5*time.Second)
		writer.Close(fctx)
		fcancel()
	}

	if len(stuck) > 0 {
		abandoned.Store(true)
		lg.Printf("shutdown: abandoned %s; database pools are left open and interrupted work will be "+
			"reprocessed idempotently after the next start", strings.Join(stuck, ", "))
		return errors.Join(runErr, ErrShutdownIncomplete)
	}
	logSummary(lg, srv, auth, exist, consumer, q)
	return runErr
}

func logSummary(lg *log.Logger, s *Server, a *crawlerauth.Authenticator, e *existence.Service, c *pgqueue.Consumer, q *pgqueue.Queue) {
	sc, es, cs := s.Counters(), e.Stats(), c.Stats()
	as := a.Stats()
	lg.Printf("ingest auth: cache_hits=%d misses=%d db_lookups=%d storage_failures=%d busy=%d",
		as.Hits, as.Misses, as.DBLookups, as.StorageFailures, as.Busy)
	lg.Printf("ingest summary: submit requests=%d accepted=%d rejected=%d queue_full=%d storage_errors=%d busy=%d auth_failures=%d | "+
		"exists requests=%d unknown=%d cache_hits=%d db_lookups=%d db_errors=%d | "+
		"consumer stored=%d already=%d quarantined=%d retried=%d storage_errors=%d lock_losses=%d",
		sc.SubmitRequests, sc.SubmitAccepted, sc.SubmitRejected, sc.QueueFull, sc.StorageErrors, sc.Busy, sc.AuthFailures,
		sc.ExistsRequests, sc.ExistsUnknown, es.CacheHits, es.DBLookups, es.DBErrors,
		cs.Stored, cs.Already, cs.Quarantined, cs.Retried, cs.StorageErrs, cs.LockLosses)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if st, err := q.Stats(ctx); err == nil {
		lg.Printf("ingest queue: %d pending (%d bytes), %d quarantined (%d bytes), used_bytes=%d",
			st.QueueRows, st.QueueBytes, st.QuarantineRows, st.QuarantineBytes, st.UsedBytes)
	}
}
