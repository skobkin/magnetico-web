package trackercheck

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/advisory"
)

// ErrBusy is returned by Store.Lock when another check holds the run lock.
var ErrBusy = errors.New("another tracker check is running")

// ErrLockLost is the cause of a RunLock's context when the database session
// that held the run lock ended (a terminated backend, a server restart, a
// broken connection): another check may hold the lock now, so the run stops
// and starts no write (see RunLock.Record for a loss during the write).
var ErrLockLost = errors.New("the database session holding the tracker check lock was lost")

// ErrOutcomeUnknown accompanies ErrLockLost when the session ended while the
// results were being written: they may or may not have been stored.
var ErrOutcomeUnknown = errors.New("the results may or may not have been stored")

// Run lock timing.
const (
	// lockCheckEvery is how often a held run lock's session is checked.
	lockCheckEvery = 30 * time.Second
	// lockPingTimeout bounds one check of the session.
	lockPingTimeout = 10 * time.Second
	// releaseTimeout bounds RunLock.Release (the unlock and the close
	// together), and closeConn: the web service gives a background task 5 s
	// to stop at shutdown (server.backgroundStopWait), even when PostgreSQL
	// does not answer.
	releaseTimeout = 2 * time.Second
)

// Store reads the tracker list and takes the run lock, under which a run's
// results are recorded in magnetico_web.tracker_status (one row per tracker:
// the latest result, the last success and the number of consecutive failed
// runs).
type Store struct {
	pool      *pgxpool.Pool
	lockCheck time.Duration // how often a held lock's session is checked
}

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool, lockCheck: lockCheckEvery} }

// Targets returns the tracker list in order (at most MaxTargets).
func (s *Store) Targets(ctx context.Context) ([]Target, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, position, url FROM magnetico_web.trackers ORDER BY position, id LIMIT $1`, MaxTargets)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Target
	for rows.Next() {
		var t Target
		if err := rows.Scan(&t.ID, &t.Position, &t.URL); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// recordSQL upserts one result. A tracker removed or given another URL while
// the check ran has no such row any more and is skipped (the SELECT returns nothing; Record
// takes advisory.TrackersWrite first, so a removal cannot commit between the
// SELECT and the foreign key check). An OK
// result sets last_ok_at and resets the failure count; a failure increments
// it; an unsupported (not checked) result leaves both as they were.
const recordSQL = `INSERT INTO magnetico_web.tracker_status AS s
    (tracker_id, checked_at, outcome, latency_ms, attempts, detail, last_ok_at, consecutive_failures)
SELECT t.id, $2, $3, $4, $5, $6,
    CASE WHEN $3 = 'ok' THEN $2::timestamptz END,
    CASE WHEN $3 IN ('ok', 'unsupported') THEN 0 ELSE 1 END
FROM magnetico_web.trackers t WHERE t.id = $1 AND t.url = $7
ON CONFLICT (tracker_id) DO UPDATE SET
    checked_at = EXCLUDED.checked_at,
    outcome = EXCLUDED.outcome,
    latency_ms = EXCLUDED.latency_ms,
    attempts = EXCLUDED.attempts,
    detail = EXCLUDED.detail,
    last_ok_at = CASE WHEN EXCLUDED.outcome = 'ok' THEN EXCLUDED.checked_at ELSE s.last_ok_at END,
    consecutive_failures = CASE
        WHEN EXCLUDED.outcome = 'ok' THEN 0
        WHEN EXCLUDED.outcome = 'unsupported' THEN s.consecutive_failures
        ELSE s.consecutive_failures + 1 END`

// beginner is a connection or a pool.
type beginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// record stores the results of one run, checked at checkedAt, in one
// transaction on db. Runs record through RunLock.Record, on the session that
// holds the run lock.
func record(ctx context.Context, db beginner, checkedAt time.Time, results []Checked) error {
	if len(results) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// Serialise with the tracker writers (the operator CLI's remove): a
		// removal in progress commits first and is then skipped, a later one
		// waits for this transaction.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisory.TrackersWrite); err != nil {
			return err
		}
		b := &pgx.Batch{}
		for _, r := range results {
			var latency *int32
			if r.Latency > 0 {
				// A reply under 1 ms is stored as 1 ms, like the CLI prints it.
				ms := int32(min(max(r.Latency.Milliseconds(), 1), 1<<31-1)) //nolint:gosec // G115: clamped above
				latency = &ms
			}
			var detail *string
			if r.Detail != "" {
				d := clipDetail(r.Detail)
				detail = &d
			}
			attempts := int16(min(max(r.Attempts, 1), MaxAttempts)) //nolint:gosec // G115: clamped to 1..5
			b.Queue(recordSQL, r.ID, checkedAt.UTC(), string(r.Outcome), latency, attempts, detail, r.URL)
		}
		return tx.SendBatch(ctx, b).Close()
	})
}

// OldestCheck returns the oldest of the latest results of the trackers a run
// checks that have one, if any: the time of the last check of the whole list.
// A check of one tracker only makes its own result newer, and a tracker never
// checked has no result.
func (s *Store) OldestCheck(ctx context.Context) (time.Time, bool, error) {
	var t *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT min(s.checked_at) FROM magnetico_web.tracker_status s
        JOIN (SELECT id FROM magnetico_web.trackers ORDER BY position, id LIMIT $1) t ON t.id = s.tracker_id`, MaxTargets).Scan(&t); err != nil {
		return time.Time{}, false, err
	}
	if t == nil {
		return time.Time{}, false, nil
	}
	return *t, true, nil
}

// Lock takes the run lock (advisory.TrackerCheck, session level); ErrBusy
// when another check holds it. The lock is held on a dedicated connection
// opened outside the pool (with the pool's settings): a run lasts minutes,
// and a pool connection held that long would be missing from the connections
// the pool keeps free for requests beside the search slots (web-v1 §2.8).
//
// The run uses the lock's Context, which ends with the cause ErrLockLost when
// the lock's session is found gone (it is checked every lockCheck), and
// records through RunLock.Record, on that same session: a session that has
// ended cannot start a write, so a run never records after losing the lock,
// even before the check notices.
func (s *Store) Lock(ctx context.Context) (*RunLock, error) {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, advisory.TrackerCheck).Scan(&ok); err != nil {
		closeConn(conn)
		return nil, err
	}
	if !ok {
		closeConn(conn)
		return nil, ErrBusy
	}
	l := &RunLock{conn: conn, watched: make(chan struct{})}
	l.ctx, l.cancel = context.WithCancelCause(ctx)
	// A check in progress outlives the run's context (a ping cut short
	// closes the connection and would look like a loss) but not Release.
	l.pingCtx, l.stopPing = context.WithCancel(context.WithoutCancel(ctx))
	go l.watch(s.lockCheck)
	return l, nil
}

// RunLock is a held run lock.
type RunLock struct {
	mu     sync.Mutex // the connection serves one query at a time
	conn   *pgx.Conn
	ctx    context.Context
	cancel context.CancelCauseFunc
	// pingCtx is the parent of the session checks; Release cancels it, so
	// that a check waiting for an unresponsive server ends at once.
	pingCtx  context.Context
	stopPing context.CancelFunc
	watched  chan struct{} // closed when watch returns
}

// Context is the run's context: Lock's context, ended with the cause
// ErrLockLost when the lock's session is lost.
func (l *RunLock) Context() context.Context { return l.ctx }

// Lost reports whether the run lock was found lost.
func (l *RunLock) Lost() bool { return errors.Is(context.Cause(l.ctx), ErrLockLost) }

// watch checks the lock's session every interval until the run ends. A
// session that is alive still holds its session-level lock; one that does not
// answer within the timeout is taken for lost (pgx closes a connection whose
// query was abandoned, which ends the session and its lock in any case).
func (l *RunLock) watch(every time.Duration) {
	defer close(l.watched)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-t.C:
		}
		l.mu.Lock()
		c, cancel := context.WithTimeout(l.pingCtx, lockPingTimeout)
		err := l.conn.Ping(c)
		cancel()
		l.mu.Unlock()
		if err != nil {
			l.cancel(ErrLockLost)
			return
		}
	}
}

// Record stores the results of the run, checked at checkedAt, in one
// transaction on the lock's session. It returns ErrLockLost without writing
// once the lock was found lost, and an error that wraps ErrLockLost when the
// session ends during the write: then the outcome is unknown, since a
// session lost during COMMIT may have committed the transaction or not.
func (l *RunLock) Record(ctx context.Context, checkedAt time.Time, results []Checked) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.Lost() {
		return ErrLockLost
	}
	err := record(ctx, l.conn, checkedAt, results)
	if err != nil && l.conn.IsClosed() {
		// The session ended (pgx closes the connection on a fatal error or a
		// broken link), and with it the lock; the transaction is all or
		// nothing, but whether it committed is not known.
		l.cancel(ErrLockLost)
		return errors.Join(ErrLockLost, ErrOutcomeUnknown, err)
	}
	return err
}

// Release releases the lock and closes its connection, within
// releaseTimeout even when the server does not answer (the session then ends
// when the server notices the closed connection, which releases the lock).
func (l *RunLock) Release() {
	l.cancel(context.Canceled)
	l.stopPing() // a check in progress ends at once
	<-l.watched
	l.mu.Lock()
	defer l.mu.Unlock()
	c, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	// Unlock explicitly, so that the next run never waits for the server to
	// notice the closed session. A query that runs out of time closes the
	// connection, so the close below then returns at once.
	_, _ = l.conn.Exec(c, `SELECT pg_advisory_unlock($1)`, advisory.TrackerCheck)
	_ = l.conn.Close(c)
}

// closeConn closes conn within releaseTimeout; ending the session releases a
// lock it still holds.
func closeConn(conn *pgx.Conn) {
	c, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	_ = conn.Close(c)
}
