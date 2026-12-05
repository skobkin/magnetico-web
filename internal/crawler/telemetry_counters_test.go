package crawler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/dht"
	"github.com/skobkin/magnetico-web/internal/crawlqueue"
	"github.com/skobkin/magnetico-web/metadata"
)

// conservation checks the identities of docs/specs/crawler-telemetry-v1.md
// §4.2 against the distinct hashes of the processed batches.
func conservation(t *testing.T, c *Counters, distinct, failOpen uint64) {
	t.Helper()
	sent := c.PrecheckHashesSent.Load()
	if got := c.PrecheckExisting.Load() + c.PrecheckMissing.Load() + c.PrecheckUnknownResponse.Load() +
		c.PrecheckFailedHashes.Load() + c.PrecheckCancelledHashes.Load(); got != sent {
		t.Errorf("sent %d != existing+missing+unknown+failed+cancelled %d", sent, got)
	}
	if got := sent + c.PrecheckUnsentHashes.Load(); got != distinct {
		t.Errorf("sent+unsent %d != distinct hashes %d", got, distinct)
	}
	if got := c.PrecheckUnknownResponse.Load() + c.PrecheckFailedHashes.Load() + c.PrecheckUnsentHashes.Load(); got != failOpen {
		t.Errorf("fail-open admitted %d, want %d", got, failOpen)
	}
}

func results(hashes ...int) []dht.Result {
	var out []dht.Result
	for _, h := range hashes {
		out = append(out, &fakeRes{h: hashN(h)})
	}
	return out
}

type cancellingExist struct{ cancel context.CancelFunc }

func (c cancellingExist) Exists(context.Context, [][20]byte) (ExistsResult, error) {
	c.cancel()
	return ExistsResult{}, errors.New("cancelled")
}

func TestPrecheckConservation(t *testing.T) {
	t.Run("successful", func(t *testing.T) {
		// The response lists a hash twice, a hash in two classes and a hash that
		// was not requested: each requested hash is still classified once.
		ex := &fakeExist{res: ExistsResult{
			Exists:  [][20]byte{hashN(1), hashN(1), hashN(99)},
			Missing: [][20]byte{hashN(2), hashN(1)},
			Unknown: [][20]byte{hashN(3), hashN(4)},
		}}
		c := &Counters{}
		p := NewPrechecker(ex, &fakeSink{}, gate(true), c, nil)
		p.process(bg, results(1, 2, 3, 4, 4, 2)) // 4 distinct
		conservation(t, c, 4, 2)
		if c.PrecheckExisting.Load() != 1 || c.PrecheckMissing.Load() != 1 || c.PrecheckUnknownResponse.Load() != 2 {
			t.Fatalf("existing %d missing %d unknown %d", c.PrecheckExisting.Load(), c.PrecheckMissing.Load(), c.PrecheckUnknownResponse.Load())
		}
		if c.PrecheckBatches.Load() != 1 || c.PrecheckRequests.Load() != 1 {
			t.Fatal("batch and request counts")
		}
	})
	t.Run("failed then paused", func(t *testing.T) {
		ex := &fakeExist{err: errors.New("down")}
		c := &Counters{}
		now := time.Unix(1000, 0)
		p := NewPrechecker(ex, &fakeSink{}, gate(true), c, nil)
		p.Now = func() time.Time { return now }
		p.Jitter = func(max time.Duration) time.Duration { return max }
		p.process(bg, results(1, 2, 3))    // failed request: 3 fail-open
		p.process(bg, results(4, 5, 5, 6)) // during the pause: 3 unsent, no request
		conservation(t, c, 6, 6)
		if c.PrecheckFailedHashes.Load() != 3 || c.PrecheckUnsentHashes.Load() != 3 || c.PrecheckRequests.Load() != 1 || c.PrecheckBatches.Load() != 2 {
			t.Fatalf("failed %d unsent %d requests %d batches %d", c.PrecheckFailedHashes.Load(), c.PrecheckUnsentHashes.Load(), c.PrecheckRequests.Load(), c.PrecheckBatches.Load())
		}
		// The summary counter keeps its meaning: both are admitted fail-open.
		if c.PrecheckUnknown.Load() != 3 {
			t.Fatalf("PrecheckUnknown %d: only the paused batch counts there, as before", c.PrecheckUnknown.Load())
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(bg)
		c := &Counters{}
		sink := &fakeSink{}
		p := NewPrechecker(cancellingExist{cancel}, sink, gate(true), c, nil)
		p.process(ctx, results(1, 2))
		conservation(t, c, 2, 0)
		if c.PrecheckCancelledHashes.Load() != 2 || len(sink.started) != 0 {
			t.Fatalf("cancelled %d, admitted %d", c.PrecheckCancelledHashes.Load(), len(sink.started))
		}
	})
	t.Run("offered and dropped", func(t *testing.T) {
		c := &Counters{}
		p := NewPrechecker(&fakeExist{}, &fakeSink{}, gate(true), c, nil)
		for i := 0; i < PrecheckBuffer+3; i++ {
			p.Offer(&fakeRes{h: hashN(i)})
		}
		if c.DHTResults.Load() != PrecheckBuffer+3 || c.PrecheckDropped.Load() != 3 || p.Buffered() != PrecheckBuffer {
			t.Fatalf("results %d dropped %d buffered %d", c.DHTResults.Load(), c.PrecheckDropped.Load(), p.Buffered())
		}
	})
}

// headQueue serves a fixed FIFO of records to the sender.
type headQueue struct {
	items []crawlqueue.Item
	at    map[int64]time.Time
}

func (q *headQueue) PlanBatch(context.Context, int, int64) (crawlqueue.Plan, error) {
	if len(q.items) == 0 {
		return crawlqueue.Plan{}, nil
	}
	return crawlqueue.Plan{Count: 1, HeadID: q.items[0].ID, LastID: q.items[0].ID, HeadEnqueuedAt: q.at[q.items[0].ID], Stop: crawlqueue.StopCount}, nil
}

func (q *headQueue) Fetch(context.Context, crawlqueue.Plan) ([]crawlqueue.Item, error) {
	return q.items[:1], nil
}

func (q *headQueue) Ack(_ context.Context, ids []int64) error {
	q.items = q.items[len(ids):]
	return nil
}

func (q *headQueue) Quarantine(_ context.Context, ids []int64, _ string, _ int) error {
	q.items = q.items[len(ids):]
	return nil
}

func TestOldestQueuedIsNeverStale(t *testing.T) {
	enq := time.Unix(1_700_000_000, 0)
	q := &headQueue{items: []crawlqueue.Item{{ID: 7}, {ID: 8}}, at: map[int64]time.Time{7: enq, 8: enq.Add(time.Minute)}}
	s := NewSender(q, &scriptedSubmitter{results: []SubmitResult{{Kind: SubmitRetryable}}}, &Counters{}, nil)
	if _, ok := s.OldestQueued(); ok {
		t.Fatal("known before any plan")
	}
	// A plan remembers the head; a long backoff does not invalidate it.
	plan, _ := q.PlanBatch(bg, 1, 1)
	s.head.remember(plan)
	if s.deliver(bg, q.items[:1]) != outcomeBackoff {
		t.Fatal("expected a retryable outcome")
	}
	if at, ok := s.OldestQueued(); !ok || !at.Equal(enq) {
		t.Fatalf("after a failed delivery: %v %v", at, ok)
	}
	// The acknowledgement of the head clears it.
	s.Client = &scriptedSubmitter{results: []SubmitResult{{Kind: SubmitAccepted}}}
	if s.deliver(bg, q.items[:1]) != outcomeProgress {
		t.Fatal("expected progress")
	}
	if _, ok := s.OldestQueued(); ok {
		t.Fatal("still known after the head was acknowledged")
	}
	// The next head; its quarantine clears it too.
	plan, _ = q.PlanBatch(bg, 1, 1)
	s.head.remember(plan)
	if at, ok := s.OldestQueued(); !ok || !at.Equal(enq.Add(time.Minute)) {
		t.Fatalf("next head: %v %v", at, ok)
	}
	s.Client = &scriptedSubmitter{results: []SubmitResult{{Kind: SubmitRecordRejected, Code: "invalid_record", Status: 400}}}
	if s.deliver(bg, q.items[:1]) != outcomeProgress {
		t.Fatal("expected a quarantine")
	}
	if _, ok := s.OldestQueued(); ok {
		t.Fatal("still known after the head was quarantined")
	}
	// An empty queue: unknown.
	plan, _ = q.PlanBatch(bg, 1, 1)
	s.head.remember(plan)
	if _, ok := s.OldestQueued(); ok {
		t.Fatal("known with an empty queue")
	}
	// Acknowledging another id leaves the head known.
	s.head.remember(crawlqueue.Plan{Count: 1, HeadID: 20, HeadEnqueuedAt: enq})
	s.head.removed([]int64{21, 22})
	if _, ok := s.OldestQueued(); !ok {
		t.Fatal("cleared by another id")
	}
}

func TestSenderRunRemembersTheHead(t *testing.T) {
	enq := time.Unix(1_700_000_000, 0)
	q := &headQueue{items: []crawlqueue.Item{{ID: 3}}, at: map[int64]time.Time{3: enq}}
	sub := &blockingSubmitter{started: make(chan struct{}), release: make(chan struct{})}
	s := NewSender(q, sub, &Counters{}, nil)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx, time.Second) }()
	<-sub.started
	if at, ok := s.OldestQueued(); !ok || !at.Equal(enq) {
		t.Fatalf("during the send: %v %v", at, ok)
	}
	close(sub.release)
	cancel()
	<-done
	if _, ok := s.OldestQueued(); ok {
		t.Fatal("known after the acknowledgement")
	}
}

type blockingSubmitter struct {
	started, release chan struct{}
	once             bool
}

func (b *blockingSubmitter) Submit(ctx context.Context, _ [][]byte) SubmitResult {
	if !b.once {
		b.once = true
		close(b.started)
		<-b.release
	}
	return SubmitResult{Kind: SubmitAccepted}
}

func TestDeliveryFailingFollowsTheOutage(t *testing.T) {
	s := NewSender(&headQueue{}, nil, &Counters{}, nil)
	if s.DeliveryFailing() {
		t.Fatal("failing at start")
	}
	s.deliveryFailed(bg, "k", "x")
	if !s.DeliveryFailing() {
		t.Fatal("not failing after a failure")
	}
	s.deliverySucceeded()
	if s.DeliveryFailing() {
		t.Fatal("failing after a success")
	}
}

// Each label of the verify group prints its own reason's count. The summary
// line test cannot show that: every count there is zero.
func TestVerifySummaryLabelsEachCount(t *testing.T) {
	got := verifySummary(metadata.VerifyRejections{
		InfohashMismatch: 1, TooDeep: 2, Decode: 3, V2Only: 4, Pieces: 5,
		HybridPaddingOnly: 6, HybridSingleFileShape: 7, HybridEmptyNode: 8, HybridFilesMismatch: 9, HybridLayout: 10,
		HybridPieceLength: 11, HybridNoLength: 12, HybridFileWithEntries: 13,
		NoFiles: 14, Other: 15,
	})
	want := "verify infohash_mismatch=1 too_deep=2 decode=3 v2_only=4 pieces=5 hybrid_padding_only=6 hybrid_single_file_shape=7 " +
		"hybrid_empty_node=8 hybrid_files_mismatch=9 hybrid_layout=10 hybrid_piece_length=11 hybrid_no_length=12 " +
		"hybrid_file_with_entries=13 no_files=14 other=15"
	if got != want {
		t.Fatalf("verify group:\n got %s\nwant %s", got, want)
	}
}

// The #70 summary line keeps its format and counters; #89 appends the verify
// group.
func TestSummaryLineIsUnchanged(t *testing.T) {
	r := newRig(t)
	sink := metadata.NewSinkWithOptions(metadata.SinkOptions{Deadline: time.Second, MaxPeersPerHash: 1, MaxActive: 1})
	t.Cleanup(sink.Terminate)
	p := &Pipeline{cfg: Config{Queue: r.q, Sink: sink}}
	c := &p.Counters
	for i, a := range []interface{ Add(uint64) uint64 }{
		&c.PrecheckRequests, &c.PrecheckExisting, &c.PrecheckUnknown, &c.PrecheckErrors, &c.PrecheckDropped,
		&c.LeechStarted, &c.LeechJoined, &c.LeechBusy, &c.LeechGate,
		&c.EnqueueAppended, &c.EnqueueDuplicate, &c.EnqueueInvalid, &c.EnqueueTooLarge, &c.DroppedQueueFull, &c.DroppedShutdown, &c.EnqueueErrors,
		&c.SendBatches, &c.SendAcked, &c.SendQuarantined, &c.SendRetryable, &c.SendAmbiguous, &c.SendUnauthorized, &c.SendUnrecognised, &c.SendGuardTrips, &c.SendBisections,
		// The telemetry-only counters never reach the line.
		&c.DHTResults, &c.PrecheckBatches, &c.PrecheckHashesSent, &c.PrecheckMissing, &c.PrecheckUnknownResponse,
		&c.PrecheckFailedHashes, &c.PrecheckCancelledHashes, &c.PrecheckUnsentHashes,
	} {
		a.Add(uint64(i + 1))
	}
	want := ("crawl summary: precheck requests=1 existing=2 unknown=3 errors=4 dropped=5 | leech started=6 joined=7 busy=8 gate=9 active=0 | " +
		"retrieval succeeded=0 exhausted=0 cancelled=0 failed_connection=0 failed_handshake=0 failed_timeout=0 timeout_connect=0 failed_protocol=0 | " +
		"enqueue appended=10 duplicate=11 invalid=12 too_large=13 crawl_dropped_queue_full=14 crawl_dropped_shutdown=15 errors=16 | " +
		"send batches=17 acked=18 quarantined=19 retryable=20 ambiguous=21 unauthorized=22 crawl_send_unrecognised_rejections=23 guard_trips=24 bisections=25 | " +
		"queue records=0 bytes=0 quarantine records=0 bytes=0 max_bytes=1073741824 | " +
		"verify infohash_mismatch=0 too_deep=0 decode=0 v2_only=0 pieces=0 hybrid_padding_only=0 hybrid_single_file_shape=0 " +
		"hybrid_empty_node=0 hybrid_files_mismatch=0 hybrid_layout=0 hybrid_piece_length=0 hybrid_no_length=0 " +
		"hybrid_file_with_entries=0 no_files=0 other=0")
	if got := p.Summary(); got != want {
		t.Fatalf("summary line changed:\n got %s\nwant %s", got, want)
	}
}
