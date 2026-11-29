package telemetry

import (
	"context"
	"math/rand/v2"
	"strconv"
	"time"

	"github.com/skobkin/magnetico-web/internal/advisory"
	"github.com/skobkin/magnetico-web/internal/opstats"
)

// Housekeeping bounds (spec §6.7).
const (
	housekeepingEvery  = 10 * time.Minute
	housekeepingJitter = time.Minute
	PassDeadline       = 10 * time.Second
	BatchRows          = 1000
	MaxBatches         = 20 // per table per pass
)

// pruneTarget is one table and its retention predicate.
type pruneTarget struct {
	table, column, keep string
}

// pruneTargets: minute rows 30 days, 5-minute rows 365 days, session rows
// 48 h after their last advancing report. Hourly, state and latest rows are
// never pruned (A7, U5).
var pruneTargets = []pruneTarget{
	{opstats.TelemetryMinute, "bucket_start", "30 days"},
	{opstats.Telemetry5Min, "bucket_start", "365 days"},
	{opstats.TelemetrySession, "last_received_at", "48 hours"},
}

func pruneSQL(t pruneTarget) string {
	return `DELETE FROM ` + schema + t.table + ` WHERE ctid = ANY (ARRAY(SELECT ctid FROM ` + schema + t.table +
		` WHERE ` + t.column + ` < now() - interval '` + t.keep + `' LIMIT ` + strconv.Itoa(BatchRows) + ` FOR UPDATE SKIP LOCKED))`
}

// RunHousekeeping prunes expired rows every 10 min ± 1 min until ctx ends,
// on the store's reserved connection. It never waits for, or runs inside,
// the statistics flush.
func (s *Store) RunHousekeeping(ctx context.Context) {
	every := s.opt.HousekeepingEvery
	for {
		d := every
		if d <= 0 {
			d = housekeepingEvery - housekeepingJitter + time.Duration(rand.Int64N(int64(2*housekeepingJitter)))
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		if !s.lastKnownReady() {
			continue // known not up or without privileges: nothing to prune
		}
		if _, err := s.Prune(ctx); err != nil && ctx.Err() == nil {
			s.logOnce("housekeeping", errClass(err), "telemetry: housekeeping failed (%s); it is retried at the next pass, reports and statistics are not affected", errClass(err))
		} else if err == nil {
			s.logOnce("housekeeping", "", "telemetry: housekeeping succeeds again")
		}
	}
}

// PruneResult reports one pass.
type PruneResult struct {
	Deleted  map[string]int64
	Batches  int
	Yielded  bool // another instance held the lock: the pass ended early
	Deadline bool // the pass deadline ended it; the backlog continues next pass
}

// Prune runs one bounded pass: per table at most MaxBatches batches of
// BatchRows rows, each its own transaction that first takes the
// transaction-scoped try-lock (released by its COMMIT or ROLLBACK, also on a
// lost connection). A failed try means another instance is pruning: the pass
// ends.
func (s *Store) Prune(ctx context.Context) (PruneResult, error) {
	res := PruneResult{Deleted: map[string]int64{}}
	ctx, cancel := context.WithTimeout(ctx, PassDeadline)
	defer cancel()
	for _, t := range pruneTargets {
		for range MaxBatches {
			if ctx.Err() != nil {
				res.Deadline = true
				return res, nil
			}
			n, locked, err := s.pruneBatch(ctx, t)
			if err != nil {
				if ctx.Err() != nil {
					res.Deadline = true
					return res, nil
				}
				return res, err
			}
			if !locked {
				res.Yielded = true
				return res, nil
			}
			res.Batches++
			res.Deleted[t.table] += n
			if n < BatchRows {
				break
			}
		}
	}
	return res, nil
}

func (s *Store) pruneBatch(ctx context.Context, t pruneTarget) (deleted int64, locked bool, err error) {
	tx, err := s.hk.Begin(ctx)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, advisory.TelemetryHousekeeping).Scan(&locked); err != nil {
		return 0, false, err
	}
	if !locked {
		return 0, false, tx.Commit(ctx)
	}
	for _, set := range []string{`SET LOCAL lock_timeout = '1s'`, `SET LOCAL statement_timeout = '5s'`} {
		if _, err := tx.Exec(ctx, set); err != nil {
			return 0, true, err
		}
	}
	tag, err := tx.Exec(ctx, pruneSQL(t))
	if err != nil {
		return 0, true, err
	}
	return tag.RowsAffected(), true, tx.Commit(ctx)
}
