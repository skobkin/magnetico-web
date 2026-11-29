package trackercheck

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Scheduling defaults of the web service's check.
const (
	// FirstDelay is the shortest wait after startup: a check never runs
	// during startup, even when one is overdue.
	FirstDelay = 2 * time.Minute
	// retryDelay is the wait after a run that could not start (database
	// unavailable); the next attempt is not a full interval away.
	retryDelay = 10 * time.Minute
	// runTimeout bounds one run: MaxTargets / concurrency rounds of probes for
	// each attempt plus the pauses fit in it.
	runTimeout = 2 * time.Hour
)

// Job is the web service's scheduled check: it runs every interval (± 10 %),
// counted from the newest stored result so that a restart does not check
// again, and never earlier than FirstDelay after startup. It takes the run
// lock, so it never overlaps a `magnetico web tracker check` or another
// instance's run (the overlapping run is skipped).
type Job struct {
	store    *Store
	runner   *Runner
	interval time.Duration
	first    time.Duration
	log      *slog.Logger
	now      func() time.Time
	jitter   func(time.Duration) time.Duration
	lastRun  time.Time
	failing  bool
}

// NewJob returns the scheduled check over pool.
func NewJob(pool *pgxpool.Pool, interval time.Duration, log *slog.Logger) *Job {
	return &Job{
		store: NewStore(pool), runner: NewRunner(), interval: interval, first: FirstDelay, log: log,
		now: time.Now, jitter: tenPercent,
	}
}

func tenPercent(d time.Duration) time.Duration {
	span := int64(d) / 5
	if span <= 0 {
		return d
	}
	return d - time.Duration(span/2) + time.Duration(rand.Int64N(span))
}

// Run schedules checks until ctx ends (server.AddBackground).
func (j *Job) Run(ctx context.Context) {
	minWait := j.first
	for {
		d := j.nextDelay(ctx, minWait)
		minWait = time.Minute
		if sleep(ctx, d) != nil {
			return
		}
		j.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
	}
}

// nextDelay is the wait before the next run: the newest stored check (or the
// last run of this process, whichever is later) plus a jittered interval,
// but at least minWait.
func (j *Job) nextDelay(ctx context.Context, minWait time.Duration) time.Duration {
	last := j.lastRun
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	newest, ok, err := j.store.NewestCheck(c)
	cancel()
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return 0
		}
		j.fail("reading the newest tracker check failed", err)
		return max(retryDelay, minWait)
	case ok && newest.After(last):
		last = newest
	}
	if last.IsZero() {
		return minWait
	}
	return max(last.Add(j.jitter(j.interval)).Sub(j.now()), minWait)
}

func (j *Job) runOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	started := j.now()
	unlock, err := j.store.Lock(ctx)
	if errors.Is(err, ErrBusy) {
		j.lastRun = started
		j.log.Info("tracker check skipped: another check is running")
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check could not start", err)
		}
		return
	}
	defer unlock()
	j.lastRun = started
	targets, err := j.store.Targets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check could not read the tracker list", err)
		}
		return
	}
	results, err := j.runner.Check(ctx, targets)
	if err != nil {
		return // cancelled: shutdown or the run timeout; nothing is recorded
	}
	if err := j.store.Record(ctx, j.now(), results); err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check results could not be stored", err)
		}
		return
	}
	j.lastRun = j.now()
	if j.failing {
		j.failing = false
		j.log.Info("tracker check recovered")
	}
	var ok, failed, unchecked int
	for _, r := range results {
		switch r.Outcome {
		case OK:
			ok++
		case Unsupported:
			unchecked++
		default:
			failed++
		}
	}
	j.log.Info("tracker check finished", "trackers", len(results), "ok", ok, "failed", failed, "not_checked", unchecked,
		"duration", j.now().Sub(started).Round(time.Second).String())
}

// fail logs a failure once per failing streak (then at debug level).
func (j *Job) fail(msg string, err error) {
	if j.failing {
		j.log.Debug(msg, "error_type", errType(err))
		return
	}
	j.failing = true
	j.log.Warn(msg, "error_type", errType(err))
}

// errType names an error without its text (which may carry a DSN or a URL).
func errType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	return "error"
}
