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
	// retryDelay is the wait after a run that sent no probe (database
	// unavailable); the next attempt is not a full interval away. A run that
	// probed counts as a run even when its results could not be stored, so a
	// failing database never multiplies the traffic to the trackers.
	retryDelay = 10 * time.Minute
	// maxClockSkew is how far in the future a stored result may lie (another
	// host's clock) and still count for the schedule; a result further ahead
	// is ignored, so that it cannot postpone the check by the difference.
	maxClockSkew = 5 * time.Minute
	// readFailed is the failure of the schedule read.
	readFailed = "reading the newest tracker check failed"
	// lockLost is the failure of a run whose run lock's session ended while
	// it probed: it stops and records nothing, as another check may hold the
	// lock now.
	lockLost = "tracker check stopped: its database session (the run lock) was lost; nothing was recorded"
	// lockLostWriting is the same loss while the results were being written:
	// a loss during COMMIT leaves it unknown whether they were stored.
	lockLostWriting = "tracker check: its database session (the run lock) was lost while storing the results; they may or may not have been stored"
	// runTimeout bounds one run: MaxTargets / concurrency rounds of probes for
	// each attempt plus the pauses fit in it.
	runTimeout = 2 * time.Hour
)

// Job is the web service's scheduled check: it runs every interval (± 10 %),
// counted from the last check of the whole list (the oldest stored result) so
// that a restart does not check again and a check of one tracker does not
// postpone it, and never earlier than FirstDelay after startup. After every
// wait it looks at the stored results again, so a `magnetico web tracker
// check` run in the meantime postpones it. It takes the run lock, so it never overlaps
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
	// failing is the message of the failure being repeated (empty: none);
	// each kind of failure is logged once as a warning until it ends.
	failing string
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
	if j.interval <= 0 {
		j.log.Warn("tracker check not scheduled: the interval must be positive", "interval", j.interval)
		return
	}
	j.offset = j.jitter(j.interval)
	if sleep(ctx, j.first) != nil {
		return
	}
	for {
		d, err := j.untilDue(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil && j.failing == readFailed {
			j.recovered()
		}
		switch {
		case err != nil:
			j.fail(readFailed, err)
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

// untilDue is the time until the next run is due: the last full check (see
// OldestCheck) or the last run of this process, whichever is later, plus the cycle's
// jittered interval; zero or less when a run is due (never checked: now). A
// stored check more than maxClockSkew in the future is ignored.
func (j *Job) untilDue(ctx context.Context) (time.Duration, error) {
	c, cancel := context.WithTimeout(ctx, 10*time.Second)
	full, ok, err := j.store.OldestCheck(c)
	cancel()
	if err != nil {
		return 0, err
	}
	last := j.lastRun
	if ok && full.After(last) && !full.After(j.now().Add(maxClockSkew)) {
		last = full
	}
	if last.IsZero() {
		return 0, nil
	}
	return last.Add(j.offset).Sub(j.now()), nil
}

// runOnce makes one run and reports whether the schedule may move on: true
// after a recorded run, after a run skipped because another check holds the
// lock and after one that is no longer due once the lock is taken (another
// check recorded results meanwhile); false when the run failed (it is tried
// again after retryDelay, or, when it had already probed, an interval after
// it).
func (j *Job) runOnce(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	started := j.now()
	lock, err := j.store.Lock(ctx)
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
	defer lock.Release()
	ctx = lock.Context()
	// Another instance or `web tracker check` may have recorded a check
	// between the schedule read and the lock: look again under the lock.
	if d, err := j.untilDue(ctx); err != nil {
		if ctx.Err() == nil {
			j.fail(readFailed, err)
		}
		return false
	} else if d > 0 {
		j.log.Info("tracker check skipped: another check finished in the meantime")
		return true
	}
	targets, err := j.store.Targets(ctx)
	if err != nil {
		if ctx.Err() == nil {
			j.fail("tracker check could not read the tracker list", err)
		}
		return false
	}
	results, err := j.runner.Check(ctx, targets)
	if lock.Lost() {
		// Probes were sent: like a run whose results could not be stored, it
		// counts for the schedule.
		j.lastRun = j.now()
		j.fail(lockLost, ErrLockLost)
		return false
	}
	if err != nil {
		return false // cancelled: shutdown or the run timeout; nothing is recorded
	}
	// The trackers were probed: the next run is an interval away even if the
	// results cannot be stored.
	j.lastRun = j.now()
	if err := lock.Record(ctx, j.now(), results); err != nil {
		switch {
		case lock.Lost():
			j.fail(lockLostWriting, err)
		case ctx.Err() == nil:
			j.fail("tracker check results could not be stored", err)
		}
		return false
	}
	j.recovered()
	logFinished(j.log, "tracker check finished", results, j.now().Sub(started))
	return true
}

// logFinished logs the counts of a recorded run.
func logFinished(log *slog.Logger, msg string, results []Checked, took time.Duration) {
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
	log.Info(msg, "trackers", len(results), "ok", ok, "failed", failed, "not_checked", unchecked,
		"duration", took.Round(time.Second).String())
}

// fail logs a failure as a warning once while it repeats (then at debug
// level); a different failure is a new warning.
func (j *Job) fail(msg string, err error) {
	if j.failing == msg {
		j.log.Debug(msg, "error_type", errType(err))
		return
	}
	j.failing = msg
	j.log.Warn(msg, "error_type", errType(err))
}

// recovered ends the failure being repeated, if any.
func (j *Job) recovered() {
	if j.failing != "" {
		j.failing = ""
		j.log.Info("tracker check recovered")
	}
}

// errType names an error without its text (which may carry a DSN or a URL).
func errType(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "deadline"
	}
	return "error"
}
