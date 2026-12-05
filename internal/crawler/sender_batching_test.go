package crawler

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/crawlqueue"
)

// --- the linger decision, with explicit wall and monotonic times -----------

func plan(count int, stop crawlqueue.StopReason, head int64, enqueued time.Time) crawlqueue.Plan {
	return crawlqueue.Plan{Count: count, Stop: stop, HeadID: head, LastID: head + int64(count) - 1, HeadEnqueuedAt: enqueued}
}

func TestSenderWaitsForLingerFromOldestRecord(t *testing.T) {
	wall := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	mono := time.Now()
	var l lingerState
	// The oldest record is 400 ms old: 600 ms of the 1 s linger are left.
	dispatch, wait := l.decide(plan(3, crawlqueue.StopNone, 1, wall.Add(-400*time.Millisecond)), time.Second, wall, mono)
	if dispatch || wait != 600*time.Millisecond {
		t.Fatalf("dispatch=%v wait=%v, want to wait 600ms", dispatch, wait)
	}
	// 600 ms later (monotonic) it is time, whatever the record count.
	dispatch, _ = l.decide(plan(5, crawlqueue.StopNone, 1, wall.Add(-400*time.Millisecond)), time.Second, wall.Add(600*time.Millisecond), mono.Add(600*time.Millisecond))
	if !dispatch {
		t.Fatal("not dispatched when the linger of the oldest record expired")
	}
	// A record already older than the linger (queued before a restart) goes at once.
	var l2 lingerState
	if dispatch, _ = l2.decide(plan(1, crawlqueue.StopNone, 9, wall.Add(-time.Hour)), time.Second, wall, mono); !dispatch {
		t.Fatal("an old record was made to wait")
	}
}

func TestSenderDispatchesAtOnceWhenTheNextRecordWouldNotFitOrTheBatchIsFull(t *testing.T) {
	wall, mono := time.Now(), time.Now()
	for _, stop := range []crawlqueue.StopReason{crawlqueue.StopBytes, crawlqueue.StopCount, crawlqueue.StopOversizeHead} {
		var l lingerState
		// A brand-new record: no linger applies once the batch cannot grow.
		if dispatch, wait := l.decide(plan(1, stop, 1, wall), time.Second, wall, mono); !dispatch || wait != 0 {
			t.Errorf("stop %v: dispatch=%v wait=%v, want an immediate dispatch", stop, dispatch, wait)
		}
	}
}

func TestSenderNeverSendsAnEmptyBatch(t *testing.T) {
	var l lingerState
	if dispatch, _ := l.decide(crawlqueue.Plan{}, time.Second, time.Now(), time.Now()); dispatch {
		t.Fatal("an empty plan was dispatched")
	}
}

func TestBackwardWallClockStepNeverExtendsTheLinger(t *testing.T) {
	wall := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	mono := time.Now()
	enq := wall // enqueued "now"
	var l lingerState
	if _, wait := l.decide(plan(1, crawlqueue.StopNone, 1, enq), time.Second, wall, mono); wait != time.Second {
		t.Fatalf("initial wait %v", wait)
	}
	// The wall clock jumps back an hour while waiting: the monotonic deadline stands.
	back := wall.Add(-time.Hour)
	dispatch, wait := l.decide(plan(1, crawlqueue.StopNone, 1, enq), time.Second, back, mono.Add(400*time.Millisecond))
	if dispatch || wait != 600*time.Millisecond {
		t.Fatalf("after a backward step: dispatch=%v wait=%v, want the remaining 600ms", dispatch, wait)
	}
	if dispatch, _ = l.decide(plan(1, crawlqueue.StopNone, 1, enq), time.Second, back, mono.Add(time.Second)); !dispatch {
		t.Fatal("the linger outlived SendLinger after a backward clock step")
	}
	// A restart with the clock behind EnqueuedAt: the same bound from the moment of observation.
	var l2 lingerState
	if _, wait := l2.decide(plan(1, crawlqueue.StopNone, 2, wall.Add(time.Hour)), time.Second, wall, mono); wait != time.Second {
		t.Fatalf("an EnqueuedAt an hour in the future waits %v, want exactly the linger", wait)
	}
}

func TestFutureEnqueuedAtIsTreatedAsNow(t *testing.T) {
	wall, mono := time.Now(), time.Now()
	var l lingerState
	_, wait := l.decide(plan(1, crawlqueue.StopNone, 1, wall.Add(24*time.Hour)), 500*time.Millisecond, wall, mono)
	if wait != 500*time.Millisecond {
		t.Fatalf("wait = %v, want 500ms", wait)
	}
}

func TestForwardWallClockStepDispatchesNoLaterThanTheLinger(t *testing.T) {
	wall, mono := time.Now(), time.Now()
	var l lingerState
	if _, wait := l.decide(plan(1, crawlqueue.StopNone, 1, wall), time.Second, wall, mono); wait != time.Second {
		t.Fatalf("wait %v", wait)
	}
	// A forward step of an hour: the monotonic deadline is unchanged (not extended, not shortened).
	dispatch, wait := l.decide(plan(1, crawlqueue.StopNone, 1, wall), time.Second, wall.Add(time.Hour), mono.Add(100*time.Millisecond))
	if dispatch || wait != 900*time.Millisecond {
		t.Fatalf("dispatch=%v wait=%v", dispatch, wait)
	}
	// A new head observed after the step is older than the linger by the wall clock: at once.
	var l2 lingerState
	if dispatch, _ = l2.decide(plan(1, crawlqueue.StopNone, 7, wall), time.Second, wall.Add(time.Hour), mono); !dispatch {
		t.Fatal("a record that is an hour old by the wall clock was made to wait")
	}
}

func TestLingerIsArmedOncePerHeadRecord(t *testing.T) {
	wall, mono := time.Now(), time.Now()
	var l lingerState
	_, w1 := l.decide(plan(1, crawlqueue.StopNone, 5, wall), time.Second, wall, mono)
	// More records arrive behind the same head: the deadline is not re-extended.
	_, w2 := l.decide(plan(40, crawlqueue.StopNone, 5, wall), time.Second, wall, mono.Add(300*time.Millisecond))
	if w1 != time.Second || w2 != 700*time.Millisecond {
		t.Fatalf("waits %v then %v", w1, w2)
	}
	// After the head was acknowledged, a new head arms a new linger.
	_, w3 := l.decide(plan(1, crawlqueue.StopNone, 46, wall), time.Second, wall, mono.Add(time.Second))
	if w3 != time.Second {
		t.Fatalf("new head waits %v, want a fresh linger", w3)
	}
}

// --- Run: real timers, a counting submitter ----------------------------------

type countingSubmitter struct {
	mu       sync.Mutex
	calls    []submitCall
	inFlight atomic.Int32
	maxIn    atomic.Int32
	results  []SubmitResult // consumed in order; then SubmitAccepted
	delay    time.Duration
}

type submitCall struct {
	at      time.Time
	records int
}

func (c *countingSubmitter) Submit(_ context.Context, payloads [][]byte) SubmitResult {
	n := c.inFlight.Add(1)
	defer c.inFlight.Add(-1)
	for {
		m := c.maxIn.Load()
		if n <= m || c.maxIn.CompareAndSwap(m, n) {
			break
		}
	}
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, submitCall{at: time.Now(), records: len(payloads)})
	if len(c.results) > 0 {
		r := c.results[0]
		c.results = c.results[1:]
		return r
	}
	return SubmitResult{Kind: SubmitAccepted, Status: 202}
}

func (c *countingSubmitter) snapshot() []submitCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]submitCall(nil), c.calls...)
}

type runRig struct {
	q      *crawlqueue.Queue
	sub    *countingSubmitter
	sender *Sender
	cancel context.CancelFunc
	done   chan struct{}
}

func startRun(t *testing.T, linger time.Duration, sub *countingSubmitter) *runRig {
	t.Helper()
	r := newUnstartedRun(t, linger, sub)
	r.start(t)
	return r
}

// newUnstartedRun builds the sender and its queue without running the sender, so a test can
// fill the queue first and take no timing from the (race-slowed, durable) appends.
func newUnstartedRun(t *testing.T, linger time.Duration, sub *countingSubmitter) *runRig {
	t.Helper()
	q, err := crawlqueue.Open(crawlqueue.Options{Dir: t.TempDir(), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = q.Close() })
	s := NewSender(q, sub, &Counters{}, nil)
	s.Linger = linger
	s.Sleep = func(ctx context.Context, d time.Duration) bool { // backoff: short, still cancellable
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Millisecond):
			return true
		}
	}
	return &runRig{q: q, sub: sub, sender: s, done: make(chan struct{})}
}

func (r *runRig) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { defer close(r.done); r.sender.Run(ctx, 2*time.Second) }()
	t.Cleanup(func() { cancel(); <-r.done })
}

func (r *runRig) add(t *testing.T, from, to int) {
	t.Helper()
	for i := from; i <= to; i++ {
		if ok, err := r.q.Append(bg, hashN(i), 1, goodPayload(t, i)); err != nil || !ok {
			t.Fatalf("append %d: %v %v", i, ok, err)
		}
	}
	r.sender.Wake()
}

func waitUntil(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Only the time of the send is checked: a test goroutine that is scheduled late
// may find the request already sent, correctly, after the linger.
func TestWakeDoesNotSendImmediately(t *testing.T) {
	r := startRun(t, 400*time.Millisecond, &countingSubmitter{})
	start := time.Now()
	r.add(t, 1, 1)
	waitUntil(t, "the lingering record to be sent", 10*time.Second, func() bool { return len(r.sub.snapshot()) == 1 })
	if d := r.sub.snapshot()[0].at.Sub(start); d < 350*time.Millisecond {
		t.Fatalf("sent after %v, before the linger expired", d)
	}
	if c := r.sub.snapshot()[0]; c.records != 1 {
		t.Fatalf("records = %d", c.records)
	}
}

// A backlog drains back to back, not one batch per linger (issue #53: the first version
// of this test timed 600 durable appends against a 400 ms window, which a race-enabled run
// on a busy host exceeds by itself). The queue is filled BEFORE the sender runs; the linger
// is far longer than any scheduling delay, so "dispatched at once" is the only way the two
// full batches can arrive within the window, and the partial remainder cannot be sent
// before its linger has run from its own enqueue time.
func TestSenderDrainsABacklogBackToBackWithOneRequestInFlight(t *testing.T) {
	const linger = 6 * time.Second
	sub := &countingSubmitter{delay: 5 * time.Millisecond}
	r := newUnstartedRun(t, linger, sub)
	filled := time.Now()
	r.add(t, 1, 600) // 256 + 256 + 88; Wake before the sender runs is harmless
	r.start(t)
	start := time.Now()
	waitUntil(t, "the two full batches", 3*time.Second, func() bool { return len(sub.snapshot()) >= 2 })
	calls := sub.snapshot()
	if calls[0].records != 256 || calls[1].records != 256 {
		t.Fatalf("batches %d and %d records, want 256 each (the hard cap)", calls[0].records, calls[1].records)
	}
	if d := calls[1].at.Sub(start); d >= linger {
		t.Fatalf("full batches were not dispatched at once (second after %v with a %v linger)", d, linger)
	}
	waitUntil(t, "the remainder", linger+20*time.Second, func() bool { return len(sub.snapshot()) == 3 })
	if sub.snapshot()[2].records != 88 || sub.snapshot()[2].at.Sub(filled) < linger {
		t.Fatalf("the partial remainder must wait for its linger: %+v", sub.snapshot()[2])
	}
	if sub.maxIn.Load() != 1 {
		t.Fatalf("%d requests in flight at once, want 1", sub.maxIn.Load())
	}
	for _, c := range sub.snapshot() {
		if c.records == 0 || c.records > SendMaxRecords {
			t.Fatalf("batch of %d records", c.records)
		}
	}
}

// What makes it one request per linger interval: everything queued goes in one
// request, and under traffic that never pauses every request waits out the
// linger of its oldest record. Nothing is counted per unit of time, which would
// measure the speed of the (durable) appends.
func TestSenderSteadyStateIsAboutOneRequestPerSecond(t *testing.T) {
	const linger = 250 * time.Millisecond
	const queued = 20
	sub := &countingSubmitter{}
	r := newUnstartedRun(t, linger, sub)
	r.add(t, 1, queued)
	r.start(t)
	waitUntil(t, "the queued records", 10*time.Second, func() bool { return len(sub.snapshot()) > 0 })
	if c := sub.snapshot(); len(c) != 1 || c[0].records != queued {
		t.Fatalf("%d queued records sent as %+v, want one request", queued, c)
	}

	// A sender that restarted the linger on every append would send nothing but
	// full batches.
	var appended []time.Time // taken before each append
	var during []submitCall
	for start := time.Now(); len(during) < 4; during = sub.snapshot()[1:] {
		if time.Since(start) > 30*time.Second {
			t.Fatalf("%d requests during continuous traffic", len(during))
		}
		appended = append(appended, time.Now())
		r.add(t, queued+len(appended), queued+len(appended))
		time.Sleep(10 * time.Millisecond)
	}
	if !slices.ContainsFunc(during, func(c submitCall) bool { return c.records < SendMaxRecords }) {
		t.Fatalf("only full batches during continuous traffic: %+v", during)
	}
	waitUntil(t, "the tail", 10*time.Second, func() bool {
		total := 0
		for _, c := range sub.snapshot() {
			total += c.records
		}
		return total == queued+len(appended)
	})
	oldest := 0
	for _, c := range sub.snapshot()[1:] {
		// The tolerance is for the wall clock, which dates the queued record.
		if d := c.at.Sub(appended[oldest]); d < linger-50*time.Millisecond {
			t.Fatalf("a request of %d records went %v after its oldest, within the %v linger", c.records, d, linger)
		}
		oldest += c.records
	}
}

func TestShutdownCutsLingerAndAttemptsOneFinalDispatch(t *testing.T) {
	t.Run("delivered", func(t *testing.T) {
		sub := &countingSubmitter{}
		r := startRun(t, time.Hour, sub)
		r.add(t, 1, 3)
		time.Sleep(100 * time.Millisecond)
		if len(sub.snapshot()) != 0 {
			t.Fatal("sent during the linger")
		}
		start := time.Now()
		r.cancel()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after shutdown")
		}
		if time.Since(start) > 3*time.Second {
			t.Fatalf("shutdown took %v", time.Since(start))
		}
		if c := sub.snapshot(); len(c) != 1 || c[0].records != 3 {
			t.Fatalf("final dispatch: %+v", c)
		}
		if st := r.q.Stats(); st.QueueRecords != 0 {
			t.Fatalf("%d records left after a successful final dispatch", st.QueueRecords)
		}
	})
	t.Run("failed keeps the rows", func(t *testing.T) {
		sub := &countingSubmitter{results: []SubmitResult{{Kind: SubmitRetryable, Status: 503}}}
		r := startRun(t, time.Hour, sub)
		r.add(t, 1, 3)
		time.Sleep(50 * time.Millisecond)
		r.cancel()
		<-r.done
		if c := sub.snapshot(); len(c) != 1 {
			t.Fatalf("attempts: %+v", c)
		}
		if st := r.q.Stats(); st.QueueRecords != 3 {
			t.Fatalf("queue holds %d records, want all 3 kept", st.QueueRecords)
		}
	})
}

// The queue is filled before the sender runs, as in the backlog test above: with the sender
// already running, 520 race-slowed durable appends can outlast the linger, and the idle poll
// then dispatches whatever has been appended so far as a partial batch.
func TestRecoveryAfterIngestOutageKeepsBackoffAndDrainsInFullBatches(t *testing.T) {
	sub := &countingSubmitter{results: []SubmitResult{{Kind: SubmitRetryable, Status: 503}, {Kind: SubmitRetryable, Status: 503}}}
	r := newUnstartedRun(t, 800*time.Millisecond, sub)
	r.add(t, 1, 520) // 256 + 256 + 8; Wake before the sender runs is harmless
	r.start(t)
	waitUntil(t, "the first two full batches after the outage", 8*time.Second, func() bool {
		ok := 0
		for _, c := range sub.snapshot() {
			if c.records == 256 {
				ok++
			}
		}
		return ok >= 4 // two failed attempts and two accepted ones, all full-size
	})
	for _, c := range sub.snapshot()[:4] {
		if c.records != 256 {
			t.Fatalf("a retry or recovery request had %d records, want full batches", c.records)
		}
	}
}
