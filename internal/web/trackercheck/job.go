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
// again, and never earlier than FirstDelay after startup. After every wait it
// looks at the stored results again, so a `magnetico web tracker check` run
// in the meantime postpones it. It takes the run lock, so it never overlaps
// that command or another instance's run (the overlapping run is skipped).
type Job struct {
	store    *Store
	runner   *Runner
	interval time.Duration
	first    time.Duration
	log      *slog.Logger
	now      func() time.Time
	jitter   func(time.Duration) time.Duration
	// offset is the jittered interval of the current cycle, drawn once per
	// cycle so that waking up early never draws a later due time.
	offset  time.Duration
	lastRun time.Time
	failing bool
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
	j.offset = j.jitter(j.interval)
	if sleep(ctx, j.first) != nil {
		return
	}
	for {
		d, err := j.untilDue(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			j.fail("reading the newest tracker check failed", err)
			d = retryDelay
		case d <= 0:
			if j.runOnce(ctx) {
				j.offset = j.jitter(j.interval)
				continue // the next due time counts from this run
			}
			d = retryDelay
		}
		if sleep(ctx, d) != nil {
			return
		}
	}
}

// untilDue is the time until the next run is due: the newest stored check or
// the last run of this process, whichever is later, plus the cycle's
// jittered interval; zero or less when a run is due (never checked: now).
func (j *Job) untilDue(ctx context.Context) (time.Duration, error) {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	newest, ok, err := j.store.NewestCheck(c)
	cancel()
	if err != nil {
		return 0, err
	}
	last := j.lastRun
	if ok && newest.After(last) {
		last = newest
	}
	if last.IsZero() {
		return 0, nil
	}
	return last.Add(j.offset).Sub(j.now()), nil
}

// runOnce makes one run and reports whether the schedule may move on: true
// after a recorded run and after a run skipped because another check holds
// the lock; false when the run failed (it is tried again after retryDelay).
func (j *Job) runOnce(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	started := j.now()
	unlock, err := j.store.Lock(ctx)
	if errors.Is(err, ErrBusy) {
		j.lastRun = started
		j.log.Info("tracker check skipped: another check is running")
		return true
	}
	if err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check could not start", err)
		}
		return false
	}
	defer unlock()
	targets, err := j.store.Targets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check could not read the tracker list", err)
		}
		return false
	}
	results, err := j.runner.Check(ctx, targets)
	if err != nil {
		return false // cancelled: shutdown or the run timeout; nothing is recorded
	}
	if err := j.store.Record(ctx, j.now(), results); err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check results could not be stored", err)
		}
		return false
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
	return true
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
