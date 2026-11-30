package trackercheck

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/advisory"
)

// ErrBusy is returned by Store.Lock when another check holds the run lock.
var ErrBusy = errors.New("another tracker check is running")

// Store reads the tracker list and records check results in
// magnetico_web.tracker_status (one row per tracker: the latest result, the
// last success and the number of consecutive failed runs).
type Store struct{ pool *pgxpool.Pool }

func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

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

// recordSQL upserts one result. A tracker removed while the check ran has no
// row in trackers any more and is skipped (the SELECT returns nothing; Record
// takes advisory.TrackersWrite first, so a removal cannot commit between the
// SELECT and the foreign key check). An OK
// result sets last_ok_at and resets the failure count; a failure increments
// it; an unsupported (not checked) result leaves both as they were.
const recordSQL = `INSERT INTO magnetico_web.tracker_status AS s
    (tracker_id, checked_at, outcome, latency_ms, attempts, detail, last_ok_at, consecutive_failures)
SELECT t.id, $2, $3, $4, $5, $6,
    CASE WHEN $3 = 'ok' THEN $2::timestamptz END,
    CASE WHEN $3 IN ('ok', 'unsupported') THEN 0 ELSE 1 END
FROM magnetico_web.trackers t WHERE t.id = $1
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

// Record stores the results of one run, checked at checkedAt, in one
// transaction.
func (s *Store) Record(ctx context.Context, checkedAt time.Time, results []Checked) error {
	if len(results) == 0 {
		return nil
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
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
			b.Queue(recordSQL, r.ID, checkedAt.UTC(), string(r.Outcome), latency, attempts, detail)
		}
		return tx.SendBatch(ctx, b).Close()
	})
}

// NewestCheck returns the newest checked_at of the stored results, if any.
func (s *Store) NewestCheck(ctx context.Context) (time.Time, bool, error) {
	var t *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT max(checked_at) FROM magnetico_web.tracker_status`).Scan(&t); err != nil {
		return time.Time{}, false, err
	}
	if t == nil {
		return time.Time{}, false, nil
	}
	return *t, true, nil
}

// Lock takes the run lock (advisory.TrackerCheck, session level) and returns
// the function that releases it; ErrBusy when another check holds it. The
// lock is held on a dedicated connection opened outside the pool (with the
// pool's settings): a run lasts minutes, and a pool connection held that
// long would be missing from the connections the pool keeps free for
// requests beside the search slots (web-v1 §2.8).
func (s *Store) Lock(ctx context.Context) (func(), error) {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	closeConn := func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Close(c) // ending the session releases a lock it still holds
	}
	var ok bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, advisory.TrackerCheck).Scan(&ok); err != nil {
		closeConn()
		return nil, err
	}
	if !ok {
		closeConn()
		return nil, ErrBusy
	}
	return func() {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Unlock explicitly, so that the next run never waits for the server
		// to notice the closed session.
		_, _ = conn.Exec(c, `SELECT pg_advisory_unlock($1)`, advisory.TrackerCheck)
		closeConn()
	}, nil
}
