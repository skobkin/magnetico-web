package trackercheck

import (
	"context"
	"sync"
	"time"
)

// Run limits.
const (
	DefaultAttempts = 3
	MaxAttempts     = 5
	// MaxTargets bounds one run (the public list is a few dozen entries; the
	// administrator listing has the same bound).
	MaxTargets  = 500
	concurrency = 8
)

// DefaultPauses are the pauses before the second and the third attempt; a
// later attempt repeats the last pause.
var DefaultPauses = []time.Duration{30 * time.Second, 2 * time.Minute}

// Target is one tracker of the list.
type Target struct {
	ID       int64
	Position int
	URL      string
}

// Checked is a target with the result of its run.
type Checked struct {
	Target
	Result
}

// Runner checks a list of trackers in rounds: every tracker is probed once,
// then the trackers with a transient failure are probed again after a pause,
// up to Attempts probes per tracker, so that a flaky connection does not mark
// a working tracker dead. The first OK, or a deterministic outcome, ends a
// tracker's run; otherwise the last attempt's result is kept.
type Runner struct {
	Probe    func(ctx context.Context, rawURL string) Result
	Attempts int // 1..MaxAttempts; 0 means DefaultAttempts
	// Pauses configures the waits before the retries (nil means
	// DefaultPauses); it is there to be set, for example to shorten the
	// waits.
	Pauses []time.Duration
	// Retrying, when set, is told before each pause how many trackers will
	// be probed again, in which attempt, and after how long.
	Retrying func(attempt, trackers int, pause time.Duration)
}

// NewRunner returns a Runner over a NewProber with the default rounds.
func NewRunner() *Runner { return &Runner{Probe: NewProber().Probe} }

func (r *Runner) attempts() int {
	switch {
	case r.Attempts <= 0:
		return DefaultAttempts
	case r.Attempts > MaxAttempts:
		return MaxAttempts
	}
	return r.Attempts
}

func (r *Runner) pause(before int) time.Duration {
	ps := r.Pauses
	if ps == nil {
		ps = DefaultPauses
	}
	if len(ps) == 0 {
		return 0
	}
	i := before - 2
	if i >= len(ps) {
		i = len(ps) - 1
	}
	return ps[i]
}

// Check runs the rounds over targets (at most MaxTargets; the rest are not
// checked) and returns one result per checked target, in input order. It
// returns ctx's error, and no results, when ctx ends first.
func (r *Runner) Check(ctx context.Context, targets []Target) ([]Checked, error) {
	if len(targets) > MaxTargets {
		targets = targets[:MaxTargets]
	}
	out := make([]Checked, len(targets))
	pending := make([]int, len(targets))
	for i, t := range targets {
		out[i].Target = t
		pending[i] = i
	}
	limit := r.attempts()
	for attempt := 1; attempt <= limit && len(pending) > 0; attempt++ {
		if attempt > 1 {
			d := r.pause(attempt)
			if r.Retrying != nil {
				r.Retrying(attempt, len(pending), d)
			}
			if err := sleep(ctx, d); err != nil {
				return nil, err
			}
		}
		r.round(ctx, out, pending, attempt)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := pending[:0]
		for _, i := range pending {
			if out[i].Outcome.Transient() {
				next = append(next, i)
			}
		}
		pending = next
	}
	return out, nil
}

// round probes the pending targets, at most `concurrency` at a time.
func (r *Runner) round(ctx context.Context, out []Checked, pending []int, attempt int) {
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for _, i := range pending {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			res := r.Probe(ctx, out[i].URL)
			res.Attempts = attempt
			out[i].Result = res
		}(i)
	}
	wg.Wait()
}

func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
