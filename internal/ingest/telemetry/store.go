// Package telemetry is the ingest side of crawler telemetry
// (docs/specs/crawler-telemetry-v1.md §5, §6.7, §6.8): one transaction per
// report on a dedicated pool, serialised per crawler by its lock row, that
// deduplicates by session and sequence and writes the minute, 5-minute and
// hourly series and the latest snapshot; the in-process rate limiter; and
// the housekeeping that prunes expired rows.
//
// Telemetry shares no connection, goroutine, lock or slot with admission,
// the existence lookup or the ingest statistics writer. A telemetry failure
// never disables the ingest statistics, and the reverse.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/opstats"
	wire "github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/persistence"
)

// Limits (spec §3.3, §5.3).
const (
	TxTimeout       = 5 * time.Second
	LockTimeout     = "2s"
	MaxLiveSessions = 4
	MaxSessions     = 64
	RateLimit       = 16 // accepted reports per crawler per minute of the database clock
	readinessTTL    = 30 * time.Second
	// ReadinessTimeout bounds one readiness evaluation (#73 status and the
	// privilege check); CleanupTimeout bounds a rollback, which runs on a
	// fresh deadline because the transaction's own may have expired.
	ReadinessTimeout = 2 * time.Second
	CleanupTimeout   = 2 * time.Second
	backoffMin       = 5 * time.Second
	backoffMax       = 60 * time.Second
	// Retry-After values of telemetry_unavailable.
	RetryConfigured = 600
	RetryTransient  = 60
	// serverTimeoutMs is TxTimeout as a PostgreSQL setting (newPool).
	serverTimeoutMs = "5000"
)

// Result is the informational result of a processed report (spec §3.2).
type Result string

const (
	Stored      Result = "stored"
	Duplicate   Result = "duplicate"
	Stale       Result = "stale"
	Rebaselined Result = "rebaselined"
	Ended       Result = "ended"
	Refused     Result = "refused"
)

// RateLimitedError: the database rate window of the crawler is full.
type RateLimitedError struct{ RetryAfter int }

func (e *RateLimitedError) Error() string { return "telemetry: rate limited" }

// UnavailableError: telemetry cannot be stored at all now (the schema is not
// up, a privilege is missing, or the store is in its failure backoff).
type UnavailableError struct {
	RetryAfter int
	Reason     string // controlled text for the log
	// cause is set when a readiness check failed transiently (the database
	// refused or broke it): no verdict, so it is not cached (ready).
	cause error
}

func (e *UnavailableError) Error() string { return "telemetry unavailable: " + e.Reason }

// ErrStorage: the report transaction failed (a lock timeout, the deadline, a
// database error). Nothing was stored.
var ErrStorage = errors.New("telemetry: the report transaction failed")

// Options configure a Store.
type Options struct {
	DSN    string
	Logger *log.Logger
	// HousekeepingEvery is the pass period (default 10 min ± 1 min).
	HousekeepingEvery time.Duration
	// Clock seam for the backoff and the readiness cache (monotonic).
	Now func() time.Time
}

// Store writes telemetry reports.
type Store struct {
	opt  Options
	log  *log.Logger
	pool *pgxpool.Pool // 2 connections: report transactions and readiness checks
	hk   *pgxpool.Pool // 1 connection: housekeeping

	mu        sync.Mutex
	checkedAt time.Time
	readyErr  error // nil: ready
	failures  int
	backoff   time.Time // the store answers unavailable until then
	logged    map[string]string

	// dbClock is a test seam: a non-nil result replaces clock_timestamp()
	// as the database clock of a report transaction. Nil in production.
	dbClock func() *time.Time
}

// New builds the store's pools (they connect lazily).
func New(opt Options) (*Store, error) {
	if opt.Logger == nil {
		opt.Logger = log.Default()
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	pool, err := newPool(opt.DSN, "magnetico-telemetry", 2)
	if err != nil {
		return nil, err
	}
	hk, err := newPool(opt.DSN, "magnetico-telemetry-housekeeping", 1)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{opt: opt, log: opt.Logger, pool: pool, hk: hk, logged: map[string]string{}}, nil
}

func newPool(dsn, app string, conns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	cfg.MaxConns, cfg.MinConns = conns, 0
	cfg.ConnConfig.RuntimeParams["application_name"] = app
	// Server-side bounds of every telemetry session, set per session so that
	// they also hold in an aborted transaction (SET LOCAL values end with the
	// abort). When a context ends, pgx closes the connection instead of
	// rolling back; a backend whose cancel request and Terminate never arrive
	// (a half-open connection) must not keep its transaction, and with it a
	// crawler's lock row, until TCP notices: no statement outlives the
	// transaction deadline, and an abandoned transaction ends after as long.
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = serverTimeoutMs
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = serverTimeoutMs
	return pgxpool.NewWithConfig(context.Background(), cfg)
}

// Close closes the pools. Call it only after every handler and the
// housekeeping goroutine have returned.
func (s *Store) Close() {
	s.pool.Close()
	s.hk.Close()
}

// logOnce writes a line when the state of key changes.
func (s *Store) logOnce(key, state, format string, args ...any) {
	s.mu.Lock()
	prev, seen := s.logged[key]
	s.logged[key] = state
	s.mu.Unlock()
	if (!seen && state == "") || prev == state {
		return
	}
	s.log.Printf(format, args...)
}

// ready evaluates telemetry readiness inside an up schema (spec §6.8),
// cached for readinessTTL: the whole schema up by #73's status, the
// telemetry privilege group complete, and the store outside its backoff.
func (s *Store) ready(ctx context.Context) error {
	now := s.opt.Now()
	s.mu.Lock()
	if now.Before(s.backoff) {
		s.mu.Unlock()
		return &UnavailableError{RetryAfter: RetryTransient, Reason: "the telemetry store is backing off after a failure"}
	}
	if !s.checkedAt.IsZero() && now.Sub(s.checkedAt) < readinessTTL {
		err := s.readyErr
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, ReadinessTimeout)
	err := s.check(cctx)
	timedOut := cctx.Err() != nil
	cancel()
	var un *UnavailableError
	switch {
	case ctx.Err() != nil:
		return err // the client went away: nothing learned
	case timedOut:
		// The database did not answer in time: a transient failure, which
		// enters the failure backoff instead of being cached as a verdict.
		s.failed("the readiness check", context.DeadlineExceeded)
		return &UnavailableError{RetryAfter: RetryTransient, Reason: "the telemetry readiness check timed out"}
	case errors.As(err, &un) && un.cause != nil:
		// The check itself failed: no verdict on the schema or the
		// privileges either, so it backs off like a timeout rather than
		// refusing every report for readinessTTL (spec §6.8).
		s.failed("the readiness check", un.cause)
		return err
	}
	s.mu.Lock()
	s.checkedAt, s.readyErr = now, err
	s.mu.Unlock()
	if err != nil {
		s.logOnce("ready", err.Error(), "telemetry: unavailable: %s", err.(*UnavailableError).Reason)
	} else {
		s.logOnce("ready", "", "telemetry: ready")
	}
	return err
}

func (s *Store) check(ctx context.Context) error {
	if err := opstats.CheckSchema(ctx, s.pool); err != nil {
		switch {
		case errors.Is(err, persistence.ErrStorageIO):
			return &UnavailableError{RetryAfter: RetryTransient, Reason: "the telemetry readiness check failed (" + errClass(err) + ")", cause: err}
		case errors.Is(err, opstats.ErrSchemaMissing):
			return &UnavailableError{RetryAfter: RetryConfigured, Reason: "the magnetico_stats schema is absent"}
		case errors.Is(err, opstats.ErrSchemaPending):
			return &UnavailableError{RetryAfter: RetryConfigured, Reason: "the magnetico_stats schema has pending migrations"}
		}
		return &UnavailableError{RetryAfter: RetryConfigured, Reason: "the magnetico_stats schema is not up to date for this release"}
	}
	missing, err := opstats.MissingPrivileges(ctx, s.pool, opstats.RoleIngest, opstats.GroupTelemetry)
	if err != nil {
		return &UnavailableError{RetryAfter: RetryTransient, Reason: "the telemetry privilege check failed (" + errClass(err) + ")", cause: err}
	}
	if len(missing) > 0 {
		return &UnavailableError{RetryAfter: RetryConfigured, Reason: fmt.Sprintf("the ingest role lacks telemetry privileges %v", missing)}
	}
	return nil
}

// lastKnownReady reports, from the readiness last evaluated by a report and
// without querying (housekeeping uses only its own connection), whether a
// housekeeping pass may run: it is false only while that verdict names a
// configured cause, the schema not up or a privilege missing (spec §15 I13),
// never after a check that failed transiently, which would otherwise stop the
// passes for as long as no report re-evaluates. Before the first evaluation
// it is true: a pass on an unready schema fails and is logged once.
func (s *Store) lastKnownReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	var un *UnavailableError
	return s.readyErr == nil || !errors.As(s.readyErr, &un) || un.RetryAfter != RetryConfigured
}

// failed puts the store into its failure backoff (5 s doubling up to 60 s).
func (s *Store) failed(what string, err error) {
	s.mu.Lock()
	s.failures++
	d := min(backoffMin<<min(s.failures-1, 4), backoffMax)
	s.backoff = s.opt.Now().Add(d)
	s.mu.Unlock()
	s.logOnce("tx", errClass(err), "telemetry: %s failed (%s); reports are refused for %s, ingestion and the ingest statistics are not affected", what, errClass(err), d)
}

func (s *Store) succeeded() {
	s.mu.Lock()
	s.failures = 0
	s.mu.Unlock()
	s.logOnce("tx", "", "telemetry: report transactions succeed again")
}

// errClass names a failure without driver text (host, user, database). An
// error that wraps several ("%w: %w", as opstats.CheckSchema builds around
// persistence.ErrStorageIO) is named by its last one, the cause.
func errClass(err error) string {
	var pgErr *pgconn.PgError
	switch {
	case errors.As(err, &pgErr):
		return "pg:" + pgErr.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}
	if m, ok := err.(interface{ Unwrap() []error }); ok {
		if errs := m.Unwrap(); len(errs) > 0 {
			return errClass(errs[len(errs)-1])
		}
	}
	return fmt.Sprintf("%T", err)
}

// Submit processes one validated report of an authenticated crawler in one
// transaction (spec §5.6). Errors: *RateLimitedError, *UnavailableError,
// ErrStorage.
func (s *Store) Submit(ctx context.Context, crawlerID string, r *wire.Report) (Result, error) {
	if err := s.ready(ctx); err != nil {
		return "", err
	}
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, TxTimeout)
	defer cancel()
	res, err := s.submit(ctx, crawlerID, r)
	var rl *RateLimitedError
	switch {
	case err == nil, errors.As(err, &rl):
		s.succeeded()
		return res, err
	case parent.Err() != nil:
		return "", ErrStorage // the client went away; not a store failure
	default:
		s.failed("a report transaction", err)
		return "", ErrStorage
	}
}

// state is the crawler's lock row.
type state struct {
	// received is the strictly increasing receipt time (§5.1): the series
	// buckets and the snapshot order. clock is the database clock itself,
	// which the rate window uses (§3.3): a backward step of the clock pins
	// received to the previous receipt, never the rate window.
	received, clock time.Time
	windowStart     *time.Time
	window          int64
}

// receipt increments of crawler_telemetry_state, in TelemetryReceiptCounters order.
type receipt [9]int64

const (
	rStored = iota
	rDuplicate
	rStale
	rRebaselined
	rAfterEnd
	rMissing
	rRefused
	rRateLimited
	rResets
)

type session struct {
	known   bool
	lastSeq int64
	lastUp  int64
	ended   bool
	// lastReceived is the receipt time of the last advancing report and
	// lastIntervalS the telemetry_interval_s it carried: the session's own
	// liveness horizon (§5.3).
	lastReceived  time.Time
	lastIntervalS int64
	counters      [wire.NumCounters]int64
}

func (s *Store) submit(ctx context.Context, crawlerID string, r *wire.Report) (res Result, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			rollback(ctx, tx)
		}
	}()
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '`+LockTimeout+`'`); err != nil {
		return "", err
	}
	// 1. The crawler lock (§5.2), 2. the strictly increasing receipt time (§5.1).
	if _, err = tx.Exec(ctx, `INSERT INTO `+schema+opstats.TelemetryState+` (crawler_id) VALUES ($1) ON CONFLICT DO NOTHING`, crawlerID); err != nil {
		return "", err
	}
	var st state
	var clockAt *time.Time
	if s.dbClock != nil {
		clockAt = s.dbClock()
	}
	if err = tx.QueryRow(ctx, selectStateSQL, crawlerID, clockAt).Scan(&st.received, &st.clock, &st.windowStart, &st.window); err != nil {
		return "", err
	}
	st.received, st.clock = st.received.UTC(), st.clock.UTC()
	var inc receipt

	// 3. The database rate window (§3.3), on the database clock rather than
	// the receipt time: any other minute than the window's, a later one or an
	// earlier one after a backward step of the clock, starts a new window.
	minute := st.clock.Truncate(time.Minute)
	if st.windowStart != nil && st.windowStart.Equal(minute) {
		if st.window >= RateLimit {
			inc[rRateLimited] = 1
			if err = s.updateState(ctx, tx, crawlerID, st, inc); err != nil {
				return "", err
			}
			if err = tx.Commit(ctx); err != nil {
				return "", err
			}
			return "", &RateLimitedError{RetryAfter: max(60-st.clock.Second(), 1)}
		}
		st.window++
	} else {
		st.windowStart, st.window = &minute, 1
	}

	// 4. The session row and the decision (§5.3).
	sess, err := s.loadSession(ctx, tx, crawlerID, r.SessionID.String())
	if err != nil {
		return "", err
	}
	gapMs := gapLimitMs(r)
	d := decide(sess, r, gapMs)
	// Admission (§5.3): a new session, or a known inactive one that an
	// advancing report would make live again, needs a free live slot. A
	// refused reactivation leaves the session row, and so its deduplication
	// state, unchanged. Each session is live by its own gap limit, from the
	// interval of its last accepted report, whatever the incoming report's.
	reactivates := sess.known && !sess.ended && !isLive(sess.lastReceived, sess.lastIntervalS, st.received) &&
		(d.result == Stored || d.result == Rebaselined)
	if (!sess.known && d.result != Refused) || reactivates {
		var live, total int64
		if err = tx.QueryRow(ctx, countSessionsSQL, crawlerID, st.received).Scan(&live, &total); err != nil {
			return "", err
		}
		if live >= MaxLiveSessions || (!sess.known && total >= MaxSessions) {
			d = decision{result: Refused}
		}
	}
	inc[d.receipt()] = 1
	if d.result == Stored {
		inc[rMissing] = d.missing
	}
	if d.reset {
		inc[rResets] = 1
	}

	// 5. The series, 6. the snapshot, 7. the session row (advancing reports).
	if d.result == Stored {
		if err = s.writeSeries(ctx, tx, crawlerID, st.received, r, d); err != nil {
			return "", err
		}
	}
	if d.result == Stored || d.result == Rebaselined {
		if err = s.writeLatest(ctx, tx, crawlerID, st.received, r); err != nil {
			return "", err
		}
		if err = s.writeSession(ctx, tx, crawlerID, st.received, r, sess.known); err != nil {
			return "", err
		}
	}
	// 8. The receipt diagnostics.
	if err = s.updateState(ctx, tx, crawlerID, st, inc); err != nil {
		return "", err
	}
	if err = tx.Commit(ctx); err != nil {
		return "", err
	}
	return d.result, nil
}

// rollback ends tx on a fresh, bounded deadline: ctx may already be done,
// and a rollback without any deadline could wait on an unresponsive server.
func rollback(ctx context.Context, tx pgx.Tx) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), CleanupTimeout)
	defer cancel()
	_ = tx.Rollback(rctx)
}

// gapLimitMs is G = max(5 × telemetry_interval_s, 15 min), from the report's
// own configuration (spec §5.3).
func gapLimitMs(r *wire.Report) int64 { return gapMsOf(reportIntervalS(r)) }

func reportIntervalS(r *wire.Report) int64 { return r.Config[wire.ConfigIndex("telemetry_interval_s")] }

// gapMsOf is G for an interval in seconds (countSessionsSQL computes the same).
func gapMsOf(intervalS int64) int64 { return max(5*intervalS*1000, 15*60*1000) }

// isLive: a session that is not ended is live while its last advancing
// report is within its own gap limit of received (spec §5.3).
func isLive(lastReceived time.Time, intervalS int64, received time.Time) bool {
	return !lastReceived.Before(received.Add(-time.Duration(gapMsOf(intervalS)) * time.Millisecond))
}

func (s *Store) loadSession(ctx context.Context, tx pgx.Tx, crawlerID, sessionID string) (session, error) {
	var sess session
	dest := []any{&sess.lastSeq, &sess.lastUp, &sess.ended, &sess.lastReceived, &sess.lastIntervalS}
	for i := range sess.counters {
		dest = append(dest, &sess.counters[i])
	}
	err := tx.QueryRow(ctx, selectSessionSQL, crawlerID, sessionID).Scan(dest...)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return session{}, nil
	case err != nil:
		return session{}, err
	}
	sess.known = true
	return sess, nil
}

// decision is the outcome of the decision table for one report.
type decision struct {
	result  Result
	reset   bool
	missing int64 // sequence numbers skipped (stored only)
	covered int64 // ms of crawler time the delta covers (stored only)
	delta   [wire.NumCounters]int64
	initial bool // a stored initial report (sessions_started)
}

func (d decision) receipt() int {
	switch d.result {
	case Stored:
		return rStored
	case Duplicate:
		return rDuplicate
	case Stale:
		return rStale
	case Rebaselined:
		return rRebaselined
	case Ended:
		return rAfterEnd
	}
	return rRefused
}

// decide applies the decision table of spec §5.3, except session admission,
// which needs the database.
func decide(sess session, r *wire.Report, gapMs int64) decision {
	if !sess.known {
		if r.Seq == 1 && r.UptimeMs <= gapMs {
			return decision{result: Stored, covered: r.UptimeMs, delta: r.Counters, initial: true}
		}
		return decision{result: Rebaselined}
	}
	switch {
	case sess.ended && r.Seq == sess.lastSeq:
		return decision{result: Duplicate}
	case sess.ended:
		return decision{result: Ended}
	case r.Seq == sess.lastSeq:
		return decision{result: Duplicate}
	case r.Seq < sess.lastSeq:
		return decision{result: Stale}
	}
	d := decision{result: Stored, missing: r.Seq - sess.lastSeq - 1, covered: r.UptimeMs - sess.lastUp}
	if r.UptimeMs <= sess.lastUp {
		return decision{result: Rebaselined, reset: true}
	}
	for i, v := range r.Counters {
		if v < sess.counters[i] {
			return decision{result: Rebaselined, reset: true}
		}
		d.delta[i] = v - sess.counters[i]
	}
	if d.covered > gapMs {
		return decision{result: Rebaselined}
	}
	return d
}

func (s *Store) writeSeries(ctx context.Context, tx pgx.Tx, crawlerID string, received time.Time, r *wire.Report, d decision) error {
	var started, gap int64
	if d.initial {
		started = 1
	}
	intervalMs := r.Config[wire.ConfigIndex("telemetry_interval_s")] * 1000
	if 2*d.covered > 3*intervalMs { // covered > 1.5 × interval
		gap = 1
	}
	args := []any{crawlerID, nil, d.covered, started, gap, r.SessionID.String()}
	for _, v := range d.delta {
		args = append(args, v)
	}
	for _, g := range r.Gauges {
		if g.Present {
			args = append(args, g.Min, g.Max, g.Sum, g.N)
		} else {
			args = append(args, nil, nil, int64(0), int64(0))
		}
	}
	buckets := map[string]time.Time{
		opstats.TelemetryMinute: received.Truncate(time.Minute),
		opstats.Telemetry5Min:   received.Truncate(5 * time.Minute),
		opstats.TelemetryHour:   received.Truncate(time.Hour),
	}
	for _, table := range opstats.TelemetrySeriesTables {
		args[1] = buckets[table]
		if _, err := tx.Exec(ctx, upsertSeries[table], args...); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) writeLatest(ctx context.Context, tx pgx.Tx, crawlerID string, received time.Time, r *wire.Report) error {
	skew := min(max(r.SentAt-received.UnixMilli(), -wire.ClockSkewMax), wire.ClockSkewMax)
	args := []any{crawlerID, received, r.SessionID.String(), r.Seq, received.Add(-time.Duration(r.UptimeMs) * time.Millisecond),
		r.UptimeMs, skew, r.Final, r.Build.Version, r.Build.Commit, r.Build.Go, r.Build.OS, r.Build.Arch}
	for i, c := range wire.Config {
		v := r.Config[i]
		switch c.Kind {
		case wire.ConfigBool:
			args = append(args, v != 0)
		case wire.ConfigLogLevel:
			args = append(args, int16(v))
		default:
			args = append(args, v)
		}
	}
	for _, g := range r.Gauges {
		if g.Present {
			args = append(args, g.Last)
		} else {
			args = append(args, nil)
		}
	}
	_, err := tx.Exec(ctx, upsertLatestSQL, args...)
	return err
}

func (s *Store) writeSession(ctx context.Context, tx pgx.Tx, crawlerID string, received time.Time, r *wire.Report, known bool) error {
	args := []any{crawlerID, r.SessionID.String(), received, r.Seq, r.UptimeMs, r.Final, reportIntervalS(r)}
	for _, v := range r.Counters {
		args = append(args, v)
	}
	sql := insertSessionSQL
	if known {
		sql = updateSessionSQL
	}
	_, err := tx.Exec(ctx, sql, args...)
	return err
}

func (s *Store) updateState(ctx context.Context, tx pgx.Tx, crawlerID string, st state, inc receipt) error {
	args := []any{crawlerID, st.received, st.windowStart, st.window}
	for _, v := range inc {
		args = append(args, v)
	}
	_, err := tx.Exec(ctx, updateStateSQL, args...)
	return err
}
