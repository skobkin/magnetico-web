package crawler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/dht"
	"github.com/skobkin/magnetico-web/internal/crawlqueue"
	"github.com/skobkin/magnetico-web/metadata"
)

// logSink records formatted log lines.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (l *logSink) printf(f string, a ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
	l.mu.Unlock()
}

func (l *logSink) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logSink) count(sub string) int {
	n := 0
	for _, s := range l.all() {
		if strings.Contains(s, sub) {
			n++
		}
	}
	return n
}

func TestParseLevel(t *testing.T) {
	for s, want := range map[string]Level{"debug": LevelDebug, "info": LevelInfo, "warn": LevelWarn, "error": LevelError} {
		if got, err := ParseLevel(s); err != nil || got != want {
			t.Errorf("%s: %v %v", s, got, err)
		}
	}
	for _, s := range []string{"", "trace", "INFO", "warning"} {
		if _, err := ParseLevel(s); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestLoggerFiltersByLevel(t *testing.T) {
	var out logSink
	l := NewLogger(LevelWarn, out.printf)
	l.Debugf("d")
	l.Infof("i")
	l.Warnf("w %d", 1)
	l.Errorf("e")
	if got := out.all(); len(got) != 2 || got[0] != "w 1" || got[1] != "e" {
		t.Fatalf("lines = %q", got)
	}
	out = logSink{}
	NewLogger(LevelDebug, out.printf).Debugf("x=%d", 2)
	if got := out.all(); len(got) != 1 || got[0] != "debug: x=2" {
		t.Fatalf("debug lines = %q", got)
	}
	var nilLogger *Logger
	nilLogger.Errorf("dropped") // must not panic
	if nilLogger.Enabled(LevelError) {
		t.Fatal("a nil logger must be disabled")
	}
}

func TestHealthReportsEachOutageAndRecoveryOnce(t *testing.T) {
	var h health
	t0 := time.Unix(1000, 0)
	if ok, _, _ := h.succeeded(t0); ok {
		t.Fatal("a success without an outage must not be a recovery")
	}
	if o := h.failed(t0); !o.mayReport || o.reported || o.attempts != 1 || o.since != 0 {
		t.Fatalf("first failure: %+v", o)
	}
	h.reportedNow(t0)
	if o := h.failed(t0.Add(30 * time.Second)); !o.mayReport || !o.reported || o.attempts != 2 || o.since != 30*time.Second {
		t.Fatalf("second failure: %+v", o)
	}
	ok, n, d := h.succeeded(t0.Add(90 * time.Second))
	if !ok || n != 2 || d != 90*time.Second {
		t.Fatalf("recovery: ok=%v n=%d d=%v", ok, n, d)
	}
	if ok, _, _ := h.succeeded(t0.Add(91 * time.Second)); ok {
		t.Fatal("a recovery is reported once")
	}
}

// Tracking is separate from logging: failures whose line was held back still
// count, an outage without a written line ends silently, and a service that
// flaps faster than startInterval yields at most one new outage per interval.
func TestHealthBoundsFlapping(t *testing.T) {
	var h health
	t0 := time.Unix(1000, 0)
	h.failed(t0)
	h.reportedNow(t0)
	h.succeeded(t0.Add(time.Second))
	if o := h.failed(t0.Add(2 * time.Second)); o.mayReport {
		t.Fatal("a second outage within startInterval must not be reported")
	}
	if ok, _, _ := h.succeeded(t0.Add(3 * time.Second)); ok {
		t.Fatal("the recovery of an unreported outage must not be reported")
	}

	// An outage whose first line is held back is reported later, with the
	// true start and attempt count, and then gets its recovery line.
	h.failed(t0.Add(4 * time.Second)) // held back
	o := h.failed(t0.Add(61 * time.Second))
	if !o.mayReport || o.reported || o.attempts != 2 || o.since != 57*time.Second {
		t.Fatalf("held-back outage after startInterval: %+v", o)
	}
	h.reportedNow(t0.Add(61 * time.Second))
	if ok, n, d := h.succeeded(t0.Add(62 * time.Second)); !ok || n != 2 || d != 58*time.Second {
		t.Fatalf("recovery: ok=%v n=%d d=%v", ok, n, d)
	}

	// startInterval counts from the last reported start (61 s), not from
	// the first failure of that outage.
	if o := h.failed(t0.Add(100 * time.Second)); o.mayReport {
		t.Fatal("within startInterval of the last reported start")
	}
	h.succeeded(t0.Add(101 * time.Second))
	if o := h.failed(t0.Add(3 * time.Minute)); !o.mayReport {
		t.Fatal("after startInterval an outage is reported again")
	}
}

func TestLimiterCountsSuppressed(t *testing.T) {
	l := newLimiter(10 * time.Second)
	t0 := time.Unix(1000, 0)
	if ok, n := l.allow("a", t0); !ok || n != 0 {
		t.Fatal("first line must pass")
	}
	for i := 1; i <= 3; i++ {
		if ok, _ := l.allow("a", t0.Add(time.Duration(i)*time.Second)); ok {
			t.Fatal("lines within the interval must be suppressed")
		}
	}
	if ok, _ := l.allow("b", t0.Add(time.Second)); !ok {
		t.Fatal("keys are independent")
	}
	if ok, n := l.allow("a", t0.Add(10*time.Second)); !ok || n != 3 {
		t.Fatalf("after the interval: ok=%v suppressed=%d, want 3", ok, n)
	}
}

func TestRetrievalObserver(t *testing.T) {
	if RetrievalObserver(NewLogger(LevelInfo, func(string, ...any) {})) != nil {
		t.Fatal("the observer must be off unless debug logging is on")
	}
	var out logSink
	obs := RetrievalObserver(NewLogger(LevelDebug, out.printf))
	fail := metadata.RetrievalEvent{Outcome: metadata.OutcomeAttemptFailed, Attempts: 1, Elapsed: 600*time.Second + 1234567*time.Nanosecond,
		Failure: metadata.AttemptFailure{Kind: metadata.FailureTimeout, Stage: metadata.StageTransfer, Cause: "deadline"}}
	for range 5 {
		obs(fail)
	}
	obs(metadata.RetrievalEvent{Outcome: metadata.OutcomeSucceeded, Attempts: 2, Size: 1234, Elapsed: 850 * time.Millisecond})
	obs(metadata.RetrievalEvent{Outcome: metadata.OutcomeExhausted, Attempts: 3, Elapsed: 2 * time.Minute})
	got := out.all()
	want := []string{
		"debug: leech: attempt 1 failed: category=timeout stage=transfer cause=deadline elapsed=10m0.001s",
		"debug: leech: metadata retrieved (1234 bytes) after 2 attempts, last attempt elapsed=850ms",
		"debug: leech: every candidate peer failed after 3 attempts, total elapsed=2m0s",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The prechecker logs the start of an outage once, reminders at most once a
// minute, and the recovery only after a lookup actually succeeded.
// Outage and recovery lines are both written at warn, so an operator at warn
// sees an outage end as well as start.
func TestPrecheckOutageAndRecovery(t *testing.T) {
	var out logSink
	ex := &fakeExist{err: errors.New("exists: HTTP 503")}
	now := time.Unix(1000, 0)
	p := NewPrechecker(ex, &fakeSink{}, gate(true), &Counters{}, NewLogger(LevelWarn, out.printf))
	p.Now = func() time.Time { return now }
	p.Jitter = func(time.Duration) time.Duration { return 0 }
	batch := func() { p.process(context.Background(), []dht.Result{&fakeRes{h: hashN(1)}}) }

	for range 3 { // three failures within a minute: one outage line
		batch()
		now = now.Add(10 * time.Second)
	}
	if got := out.count("failed (exists: HTTP 503)"); got != 1 {
		t.Fatalf("outage lines = %d, want 1: %q", got, out.all())
	}
	if out.count("recovered") != 0 {
		t.Fatal("no recovery before a success")
	}
	now = now.Add(time.Minute)
	batch()
	if got := out.count("still failing (exists: HTTP 503; 4 failed attempts over 1m30s)"); got != 1 {
		t.Fatalf("reminder lines: %q", out.all())
	}

	ex.err = nil
	now = now.Add(time.Minute)
	batch()
	if got := out.count("recovered after 4 failed attempts over 2m30s"); got != 1 {
		t.Fatalf("recovery lines: %q", out.all())
	}
	batch()
	if out.count("recovered") != 1 {
		t.Fatal("the recovery is reported once")
	}
}

// A paused prechecker admits fail-open without asking ingest; that is not a
// success and must not end the outage.
func TestPrecheckPauseIsNotRecovery(t *testing.T) {
	var out logSink
	ex := &fakeExist{err: errors.New("exists: request failed (timeout)")}
	now := time.Unix(1000, 0)
	p := NewPrechecker(ex, &fakeSink{}, gate(true), &Counters{}, NewLogger(LevelInfo, out.printf))
	p.Now = func() time.Time { return now }
	p.Jitter = func(d time.Duration) time.Duration { return d }
	batch := func() { p.process(context.Background(), []dht.Result{&fakeRes{h: hashN(1)}}) }
	batch() // fails, pauses for 1 s
	ex.err = nil
	batch() // still paused: admitted fail-open, Exists not called
	if ex.calls != 1 || out.count("recovered") != 0 {
		t.Fatalf("calls=%d lines=%q", ex.calls, out.all())
	}
	now = now.Add(2 * time.Second)
	batch()
	if ex.calls != 2 || out.count("recovered after 1 failed attempts") != 1 {
		t.Fatalf("calls=%d lines=%q", ex.calls, out.all())
	}
}

// scriptedSubmitter returns the queued results in order.
type scriptedSubmitter struct{ results []SubmitResult }

func (s *scriptedSubmitter) Submit(context.Context, [][]byte) SubmitResult {
	r := s.results[0]
	s.results = s.results[1:]
	return r
}

// ackQueue is a SendQueue whose Ack can be made to fail.
type ackQueue struct {
	ackErr error
	acked  int
}

func (q *ackQueue) PlanBatch(context.Context, int, int64) (crawlqueue.Plan, error) {
	return crawlqueue.Plan{}, nil
}
func (q *ackQueue) Fetch(context.Context, crawlqueue.Plan) ([]crawlqueue.Item, error) {
	return nil, nil
}
func (q *ackQueue) Ack(_ context.Context, ids []int64) error {
	if q.ackErr != nil {
		return q.ackErr
	}
	q.acked += len(ids)
	return nil
}
func (q *ackQueue) Quarantine(context.Context, []int64, string, int) error { return nil }

func TestSenderOutageAndRecovery(t *testing.T) {
	var out logSink
	sub := &scriptedSubmitter{results: []SubmitResult{
		{Kind: SubmitRetryable, Cause: "connection error"},
		{Kind: SubmitRetryable, Status: 503},
		{Kind: SubmitAccepted, Status: 202}, // Ack fails: not a recovery yet
		{Kind: SubmitAccepted, Status: 202},
		{Kind: SubmitAccepted, Status: 202},
	}}
	q := &ackQueue{}
	s := NewSender(q, sub, &Counters{}, NewLogger(LevelWarn, out.printf))
	items := []crawlqueue.Item{{ID: 1, Payload: []byte("{}")}}
	ctx := context.Background()

	s.deliver(ctx, items)
	s.deliver(ctx, items) // throttled: same outage, within a minute
	if got := out.all(); len(got) != 1 || got[0] != "send: ingest unreachable (connection error); records stay queued, retrying with backoff" {
		t.Fatalf("lines = %q", got)
	}
	q.ackErr = errors.New("disk")
	s.deliver(ctx, items)
	if out.count("recovered") != 0 {
		t.Fatalf("a failed local acknowledgement must not end the outage: %q", out.all())
	}
	q.ackErr = nil
	s.deliver(ctx, items)
	s.deliver(ctx, items)
	if got := out.count("send: delivery to ingest recovered after 2 failed attempts over"); got != 1 {
		t.Fatalf("recovery lines: %q", out.all())
	}
}

// A new outage within a minute of the last line for the same key is held back
// by the per-key throttle like any other line (the delivery spec allows at
// most one line per key per minute), and because no line of it was written,
// its end is not reported either.
func TestSenderNewOutageHonoursTheKeyThrottle(t *testing.T) {
	var out logSink
	sub := &scriptedSubmitter{results: []SubmitResult{
		{Kind: SubmitRetryable, Cause: "connection error"},
		{Kind: SubmitAccepted, Status: 202},
		{Kind: SubmitRetryable, Cause: "connection error"}, // new outage, same key, within a minute
		{Kind: SubmitAccepted, Status: 202},
	}}
	s := NewSender(&ackQueue{}, sub, &Counters{}, NewLogger(LevelWarn, out.printf))
	items := []crawlqueue.Item{{ID: 1, Payload: []byte("{}")}}
	for range 4 {
		s.deliver(context.Background(), items)
	}
	// The duration of the outage is wall time and is not part of the check.
	if got := out.all(); len(got) != 2 ||
		got[0] != "send: ingest unreachable (connection error); records stay queued, retrying with backoff" ||
		!strings.HasPrefix(got[1], "send: delivery to ingest recovered after 1 failed attempts over ") {
		t.Fatalf("lines = %q", got)
	}
}

// The prechecker's first line of an outage whose start was held back reports
// the start with the attempts so far, and the outage then gets its recovery.
func TestPrecheckHeldBackStartIsReportedLater(t *testing.T) {
	var out logSink
	ex := &fakeExist{err: errors.New("exists: HTTP 503")}
	now := time.Unix(1000, 0)
	p := NewPrechecker(ex, &fakeSink{}, gate(true), &Counters{}, NewLogger(LevelWarn, out.printf))
	p.Now = func() time.Time { return now }
	p.Jitter = func(time.Duration) time.Duration { return 0 }
	batch := func() { p.process(context.Background(), []dht.Result{&fakeRes{h: hashN(1)}}) }

	batch() // outage 1: start line
	ex.err = nil
	now = now.Add(10 * time.Second)
	batch() // recovery line
	ex.err = errors.New("exists: HTTP 503")
	now = now.Add(10 * time.Second)
	batch() // outage 2 starts within a minute: held back
	now = now.Add(10 * time.Second)
	batch() // still within a minute: held back
	ex.err = nil
	now = now.Add(5 * time.Second)
	batch() // outage 2 ends silently
	ex.err = errors.New("exists: HTTP 503")
	now = now.Add(5 * time.Second)
	batch() // outage 3 starts 40 s after the last line: held back
	now = now.Add(30 * time.Second)
	batch() // 70 s after the last line: reported as the start, with the count
	ex.err = nil
	now = now.Add(30 * time.Second)
	batch()

	want := []string{
		"precheck: the ingest existence lookup failed (exists: HTTP 503); continuing without it (fail-open, bounded by the local queue limit) and retrying with backoff",
		"precheck: the ingest existence lookup recovered after 1 failed attempts over 10s; hashes that ingest already stores are skipped again",
		"precheck: the ingest existence lookup failed (exists: HTTP 503; 2 failed attempts over 30s); continuing without it (fail-open, bounded by the local queue limit) and retrying with backoff",
		"precheck: the ingest existence lookup recovered after 2 failed attempts over 1m0s; hashes that ingest already stores are skipped again",
	}
	if got := out.all(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines =\n%s", strings.Join(got, "\n"))
	}
}

// A line filtered out by the log level is not emitted, so it neither arms the
// throttle nor marks the outage reported, while the outage is still tracked
// and counted.
func TestFilteredOutageLinesAreNotReported(t *testing.T) {
	var out logSink
	sub := &scriptedSubmitter{results: []SubmitResult{
		{Kind: SubmitRetryable, Cause: "connection error"},
		{Kind: SubmitRetryable, Cause: "connection error"},
	}}
	s := NewSender(&ackQueue{}, sub, &Counters{}, NewLogger(LevelError, out.printf))
	items := []crawlqueue.Item{{ID: 1, Payload: []byte("{}")}}
	s.deliver(context.Background(), items)
	if s.throttledLog(LevelWarn, "retryable", "x") {
		t.Fatal("a filtered-out line must not count as emitted")
	}
	s.deliver(context.Background(), items)
	if len(s.lastDiag) != 0 || s.health.reported || s.health.attempts != 2 {
		t.Fatalf("sender: lastDiag=%v reported=%v attempts=%d", s.lastDiag, s.health.reported, s.health.attempts)
	}

	ex := &fakeExist{err: errors.New("exists: HTTP 503")}
	counters := &Counters{}
	p := NewPrechecker(ex, &fakeSink{}, gate(true), counters, NewLogger(LevelError, out.printf))
	now := time.Unix(1000, 0)
	p.Now = func() time.Time { return now }
	p.Jitter = func(time.Duration) time.Duration { return 0 }
	p.process(context.Background(), []dht.Result{&fakeRes{h: hashN(1)}})
	if !p.lastLog.IsZero() || p.health.reported || p.health.attempts != 1 || counters.PrecheckErrors.Load() != 1 {
		t.Fatalf("precheck: lastLog=%v reported=%v attempts=%d errors=%d",
			p.lastLog, p.health.reported, p.health.attempts, counters.PrecheckErrors.Load())
	}
	if got := out.all(); len(got) != 0 {
		t.Fatalf("lines = %q", got)
	}
}

// A failure while the request context is already cancelled (shutdown after
// the grace period) is not an outage.
func TestSenderIgnoresShutdownFailures(t *testing.T) {
	var out logSink
	sub := &scriptedSubmitter{results: []SubmitResult{{Kind: SubmitRetryable, Cause: "cancelled"}}}
	s := NewSender(&ackQueue{}, sub, &Counters{}, NewLogger(LevelDebug, out.printf))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.deliver(ctx, []crawlqueue.Item{{ID: 1}})
	if got := out.all(); len(got) != 0 {
		t.Fatalf("lines = %q", got)
	}
}
