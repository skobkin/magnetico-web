package trackercheck

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// scripted returns, per URL, the outcomes of successive probes (the last one
// repeats) and counts the probes.
type scripted struct {
	mu     sync.Mutex
	script map[string][]Outcome
	probes map[string]int
}

func (s *scripted) probe(_ context.Context, u string) Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probes == nil {
		s.probes = map[string]int{}
	}
	seq := s.script[u]
	i := min(s.probes[u], len(seq)-1)
	s.probes[u]++
	return Result{Outcome: seq[i], Detail: string(seq[i])}
}

func TestRunnerRetriesOnlyTransientFailures(t *testing.T) {
	s := &scripted{script: map[string][]Outcome{
		"flaky":   {Timeout, OK},
		"dead":    {ConnectError},
		"ok":      {OK},
		"private": {Refused},
		"bad":     {Invalid},
		"ws":      {Unsupported},
		"proxy":   {NotTracker, NotTracker, OK},
	}}
	type retry struct {
		attempt, trackers int
		pause             time.Duration
	}
	var retries []retry
	r := &Runner{Probe: s.probe, Pauses: []time.Duration{time.Millisecond, 2 * time.Millisecond},
		Retrying: func(a, n int, d time.Duration) { retries = append(retries, retry{a, n, d}) }}
	var targets []Target
	for i, u := range []string{"flaky", "dead", "ok", "private", "bad", "ws", "proxy"} {
		targets = append(targets, Target{ID: int64(i + 1), Position: i + 1, URL: u})
	}
	got, err := r.Check(context.Background(), targets)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		o        Outcome
		attempts int
	}{
		"flaky": {OK, 2}, "dead": {ConnectError, 3}, "ok": {OK, 1}, "private": {Refused, 1},
		"bad": {Invalid, 1}, "ws": {Unsupported, 1}, "proxy": {OK, 3},
	}
	for i, c := range got {
		if c.Target != targets[i] {
			t.Fatalf("result %d is for %+v", i, c.Target)
		}
		w := want[c.URL]
		if c.Outcome != w.o || c.Attempts != w.attempts || s.probes[c.URL] != w.attempts {
			t.Errorf("%s: %s after %d attempts (%d probes), want %s after %d", c.URL, c.Outcome, c.Attempts, s.probes[c.URL], w.o, w.attempts)
		}
	}
	if len(retries) != 2 || retries[0] != (retry{2, 3, time.Millisecond}) || retries[1] != (retry{3, 2, 2 * time.Millisecond}) {
		t.Fatalf("retries %+v", retries)
	}
}

func TestRunnerAttemptsAndPauses(t *testing.T) {
	r := &Runner{}
	if r.attempts() != DefaultAttempts || r.pause(2) != 30*time.Second || r.pause(3) != 2*time.Minute || r.pause(5) != 2*time.Minute {
		t.Fatalf("defaults: %d attempts, pauses %v %v %v", r.attempts(), r.pause(2), r.pause(3), r.pause(5))
	}
	if (&Runner{Attempts: 99}).attempts() != MaxAttempts {
		t.Fatal("attempts are not capped")
	}
	s := &scripted{script: map[string][]Outcome{"dead": {Timeout}}}
	one := &Runner{Probe: s.probe, Attempts: 1}
	got, err := one.Check(context.Background(), []Target{{ID: 1, URL: "dead"}})
	if err != nil || len(got) != 1 || got[0].Attempts != 1 || s.probes["dead"] != 1 {
		t.Fatalf("single pass: %+v %v", got, err)
	}
}

func TestRunnerStopsDuringAPause(t *testing.T) {
	s := &scripted{script: map[string][]Outcome{"dead": {Timeout}}}
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{Probe: s.probe, Pauses: []time.Duration{time.Hour},
		Retrying: func(int, int, time.Duration) { cancel() }}
	start := time.Now()
	got, err := r.Check(ctx, []Target{{ID: 1, URL: "dead"}})
	if !errors.Is(err, context.Canceled) || got != nil || time.Since(start) > 5*time.Second {
		t.Fatalf("got %+v, %v after %v", got, err, time.Since(start))
	}
}

func TestRunnerBoundsTheList(t *testing.T) {
	s := &scripted{script: map[string][]Outcome{"x": {OK}}}
	targets := make([]Target, MaxTargets+10)
	for i := range targets {
		targets[i] = Target{ID: int64(i + 1), URL: "x"}
	}
	got, err := (&Runner{Probe: s.probe}).Check(context.Background(), targets)
	if err != nil || len(got) != MaxTargets {
		t.Fatalf("%d results, %v", len(got), err)
	}
}
