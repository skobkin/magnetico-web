package admincli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/skobkin/magnetico-web/internal/web/trackercheck"
)

// TrackerCheck's errors when the session holding the run lock ends during the
// probes, and while the results are written (a loss during COMMIT leaves the
// outcome unknown).
var (
	errLockLost        = cmdErr("the database session holding the tracker check lock was lost; nothing was recorded")
	errLockLostWriting = cmdErr("the database session holding the tracker check lock was lost while storing the results; they may or may not have been stored")
)

// TrackerCheck implements `magnetico web tracker check`: it checks every
// tracker now (web-v1 §8.3.6), records the results for the administrator
// trackers page, as the scheduled check does, and prints one line per
// tracker: position, id, outcome, attempts, latency, URL and the detail,
// separated by tabs. Dead trackers are a result, not a failure of the
// command. It shares the run lock with the web service's scheduled check.
func TrackerCheck(ctx context.Context, e *Env, attempts int) error {
	progress := e.Progress
	if progress == nil {
		progress = io.Discard
	}
	lock, err := e.Checks.Lock(ctx)
	if errors.Is(err, trackercheck.ErrBusy) {
		return cmdErr("another tracker check is running (the web service's scheduled check or another command); try again later")
	}
	if err != nil {
		return err
	}
	defer lock.Release()
	// The run stops when the session holding the lock is lost: another check
	// may hold the lock then.
	ctx = lock.Context()
	targets, err := e.Checks.Targets(ctx)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		_, _ = fmt.Fprintln(progress, "the tracker list is empty")
		return nil
	}
	runner := *e.CheckRunner
	runner.Attempts = attempts
	runner.Retrying = func(attempt, trackers int, pause time.Duration) {
		_, _ = fmt.Fprintf(progress, "%d tracker(s) did not answer; attempt %d of %d in %s\n", trackers, attempt, attempts, pause)
	}
	results, err := runner.Check(ctx, targets)
	if lock.Lost() {
		return errLockLost
	}
	if err != nil {
		return err
	}
	if err := lock.Record(ctx, time.Now(), results); err != nil {
		if lock.Lost() {
			return errLockLostWriting
		}
		return err
	}
	var ok, failed, unchecked int
	for _, r := range results {
		latency := "-"
		if r.Latency > 0 {
			latency = strconv.FormatInt(max(r.Latency.Milliseconds(), 1), 10) + "ms"
		}
		e.printf("%d\t%d\t%s\t%d\t%s\t%s\t%s\n", r.Position, r.ID, r.Outcome, r.Attempts, latency, r.URL, r.Detail)
		switch r.Outcome {
		case trackercheck.OK:
			ok++
		case trackercheck.Unsupported:
			unchecked++
		default:
			failed++
		}
	}
	_, _ = fmt.Fprintf(progress, "%d tracker(s): %d answered, %d failed, %d not checked; results recorded for the administrator page\n",
		len(results), ok, failed, unchecked)
	return nil
}
