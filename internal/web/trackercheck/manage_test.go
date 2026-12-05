package trackercheck

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"
)

// startManual runs a Manual over the runtime role with a scripted probe; stop
// ends its lifetime and waits for Run to return.
func startManual(t *testing.T, e *dbEnv, probe func(context.Context, string) Result) (m *Manual, stop func()) {
	t.Helper()
	m = NewManual(e.runtime, slog.New(slog.DiscardHandler))
	m.runner = &Runner{Probe: probe, Attempts: 1}
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	stop = func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("Run did not return after its context ended")
		}
	}
	t.Cleanup(stop)
	// Run publishes the lifetime context before it blocks.
	started := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.base != nil
	}
	for deadline := time.Now().Add(5 * time.Second); !started(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Run never started")
		}
	}
	return m, stop
}

func idle(t *testing.T, m *Manual) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); m.Running(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the check never ended")
		}
	}
}

func rows(t *testing.T, e *dbEnv) (n int) {
	t.Helper()
	if err := e.owner.QueryRow(bg, `SELECT count(*) FROM magnetico_web.tracker_status`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestManualCheckRunsInTheBackgroundAndRefusesASecondOne(t *testing.T) {
	e := newDB(t)
	gate := make(chan struct{})
	m, _ := startManual(t, e, func(ctx context.Context, _ string) Result {
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return Result{Outcome: OK}
	})
	request, endRequest := context.WithCancel(bg)
	if err := m.Start(request, 0); err != nil {
		t.Fatal(err)
	}
	endRequest() // the answer was sent: the check goes on
	if !m.Running() {
		t.Fatal("not running")
	}
	if err := m.Start(bg, 0); !errors.Is(err, ErrBusy) {
		t.Fatalf("second check: %v, want ErrBusy", err)
	}
	close(gate)
	idle(t, m)
	if n := rows(t, e); n != 3 {
		t.Fatalf("%d results, want 3", n)
	}
}

func TestManualCheckOfOneTracker(t *testing.T) {
	e := newDB(t)
	m, _ := startManual(t, e, func(context.Context, string) Result { return Result{Outcome: OK} })
	if err := m.Start(bg, 999999); !errors.Is(err, ErrNoTracker) {
		t.Fatalf("unknown tracker: %v", err)
	}
	// The refusal released the run lock.
	if err := m.Start(bg, e.ids[1]); err != nil {
		t.Fatal(err)
	}
	idle(t, m)
	if _, ok := e.status(e.ids[1]); !ok || rows(t, e) != 1 {
		t.Fatalf("results: %d", rows(t, e))
	}
}

func TestManualCheckStopsWithTheService(t *testing.T) {
	e := newDB(t)
	m, stop := startManual(t, e, func(ctx context.Context, _ string) Result {
		<-ctx.Done()
		return Result{Outcome: Timeout}
	})
	if err := m.Start(bg, 0); err != nil {
		t.Fatal(err)
	}
	stop()
	if m.Running() || rows(t, e) != 0 {
		t.Fatalf("running %v, %d results after shutdown", m.Running(), rows(t, e))
	}
	if err := m.Start(bg, 0); !errors.Is(err, ErrStopped) {
		t.Fatalf("a check after shutdown: %v", err)
	}
}

// A tracker whose URL was edited while it was probed keeps no result of the
// old URL.
func TestRecordSkipsATrackerWhoseURLChangedDuringTheRun(t *testing.T) {
	e := newDB(t)
	store := NewStore(e.runtime)
	targets, err := store.Targets(bg)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE magnetico_web.trackers SET url = 'udp://192.0.2.9:6969/announce' WHERE id = $1`, e.ids[0])
	lock, err := store.Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	var results []Checked
	for _, target := range targets {
		results = append(results, Checked{Target: target, Result: Result{Outcome: OK, Attempts: 1}})
	}
	if err := lock.Record(bg, time.Now(), results); err != nil {
		t.Fatal(err)
	}
	var edited, all int
	if err := e.owner.QueryRow(bg, `SELECT count(*) FILTER (WHERE tracker_id = $1), count(*) FROM magnetico_web.tracker_status`,
		e.ids[0]).Scan(&edited, &all); err != nil {
		t.Fatal(err)
	}
	if edited != 0 || all != len(e.ids)-1 {
		t.Fatalf("results: %d for the edited tracker, %d in all", edited, all)
	}
}
