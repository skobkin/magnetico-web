package metadata

import (
	"context"
	"errors"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skobkin/magnetico-web/bencode"
	"github.com/skobkin/magnetico-web/dht"
	"github.com/skobkin/magnetico-web/internal/netpolicy"
	"github.com/skobkin/magnetico-web/persistence"
)

const (
	// PeerIDLength The peer_id is exactly 20 bytes (characters) long.
	// https://wiki.theory.org/BitTorrentSpecification#peer_id
	PeerIDLength = 20
	// PeerPrefix Azureus-style
	PeerPrefix = "-UT3600-"

	// DefaultMaxActiveLeeches bounds simultaneously running leeches
	// (docs/specs/crawler-ingest-delivery-v1.md §8): worst-case in-flight
	// metadata memory is DefaultMaxActiveLeeches × MAX_METADATA_SIZE.
	DefaultMaxActiveLeeches = 32
	// drainCapacity is the fixed capacity of the result channel.
	drainCapacity = 16
)

type Metadata struct {
	InfoHash []byte
	// Name should be thought of "Title" of the torrent. For single-file torrents, it is the name
	// of the file, and for multi-file torrents, it is the name of the root directory.
	Name         string
	TotalSize    uint64
	DiscoveredOn int64
	// Files must be populated for both single-file and multi-file torrents!
	Files []persistence.File
}

// SinkStatus is the outcome of TrySink.
type SinkStatus int

const (
	// SinkStarted: a new leech was started for the hash.
	SinkStarted SinkStatus = iota
	// SinkJoined: a leech for the hash is already running; the new peers
	// were merged into its candidate list.
	SinkJoined
	// SinkBusy: the active-leech limit is reached; nothing was started.
	SinkBusy
	// SinkIgnored: no usable (allowed) peer address.
	SinkIgnored
	// SinkClosed: the sink was terminated.
	SinkClosed
)

// SinkOptions configures NewSinkWithOptions.
type SinkOptions struct {
	Deadline time.Duration
	// MaxPeersPerHash caps the candidate peers kept per info hash (the
	// historical "leech max n").
	MaxPeersPerHash int
	// MaxActive bounds concurrently running leeches (default 32).
	MaxActive int
	// Policy decides which peers may be contacted; nil means
	// netpolicy.Default(). It is applied when peers are added and again when
	// a connection is dialled.
	Policy *netpolicy.Policy
	// Observe, when set, receives every retrieval event (debug diagnostics).
	// It is called from the leech goroutines and must not block. Events carry
	// no info hash, peer address or peer-supplied text.
	Observe func(RetrievalEvent)
	// Warnf receives operational warnings: metadata rejected for excessive
	// bencode nesting, at most once per nestingWarnInterval with fixed text.
	// nil means log.Printf.
	Warnf func(format string, args ...any)
}

// nestingWarnInterval spaces out the over-deep metadata warnings: a hostile
// swarm can produce them far faster than they are worth logging.
const nestingWarnInterval = time.Hour

// Sink fetches torrent metadata from peers. It is context-aware: Terminate
// cancels every running leech (their connections are closed), waits for all
// of them to return, and only then closes the Drain channel, so a leech can
// never send on a closed channel.
type Sink struct {
	PeerID   []byte
	deadline time.Duration
	drain    chan Metadata

	incomingInfoHashes *infoHashes
	policy             *netpolicy.Policy
	sem                chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool

	droppedShutdown atomic.Uint64
	outcomes        retrievalCounters
	observe         func(RetrievalEvent)
	warnf           func(format string, args ...any)

	nestingMu     sync.Mutex
	nestingWarned time.Time // the last nesting warning (monotonic in production)
}

// NewSink keeps the historical signature; the active-leech limit is
// DefaultMaxActiveLeeches.
func NewSink(deadline time.Duration, maxNLeeches int, policy *netpolicy.Policy) *Sink {
	return NewSinkWithOptions(SinkOptions{Deadline: deadline, MaxPeersPerHash: maxNLeeches, Policy: policy})
}

// NewSinkWithOptions builds a Sink.
func NewSinkWithOptions(o SinkOptions) *Sink {
	if o.MaxActive <= 0 {
		o.MaxActive = DefaultMaxActiveLeeches
	}
	if o.Policy == nil {
		o.Policy = netpolicy.Default()
	}
	ms := new(Sink)
	ms.policy = o.Policy
	ms.observe = o.Observe
	ms.warnf = o.Warnf
	if ms.warnf == nil {
		ms.warnf = log.Printf
	}
	ms.PeerID = randomID()
	ms.deadline = o.Deadline
	ms.drain = make(chan Metadata, drainCapacity)
	ms.incomingInfoHashes = newInfoHashes(o.MaxPeersPerHash, o.Policy)
	ms.sem = make(chan struct{}, o.MaxActive)
	ms.ctx, ms.cancel = context.WithCancel(context.Background())
	return ms
}

// Active is the number of running leeches.
func (ms *Sink) Active() int { return len(ms.sem) }

// Outcomes returns a snapshot of the retrieval outcome counters.
func (ms *Sink) Outcomes() RetrievalStats { return ms.outcomes.snapshot() }

func (ms *Sink) emit(ev RetrievalEvent) {
	if ms.observe != nil {
		ms.observe(ev)
	}
}

// warnTooDeep writes the throttled over-deep metadata warning. The text is
// fixed: nothing peer-controlled is logged. The interval is measured on the
// monotonic clock, so a wall-clock step cannot lengthen it.
func (ms *Sink) warnTooDeep(now time.Time) {
	ms.nestingMu.Lock()
	if !ms.nestingWarned.IsZero() && now.Sub(ms.nestingWarned) < nestingWarnInterval {
		ms.nestingMu.Unlock()
		return
	}
	ms.nestingWarned = now
	ms.nestingMu.Unlock()
	ms.warnf("dropping peer metadata: bencode nesting deeper than %d levels", MaxNestingDepth)
}

// metadataTooDeep reports a failure caused by over-deep metadata (rejected
// at the verify stage), not by an over-deep extension handshake or
// ut_metadata header: those are bounded by MaxExtensionNesting, are not
// metadata and must not trigger (or use up) the metadata warning.
func metadataTooDeep(err error) bool {
	var ae *AttemptError
	return errors.As(err, &ae) && ae.Stage == StageVerify && errors.Is(err, bencode.ErrNestingTooDeep)
}

// DroppedOnShutdown counts results discarded because the sink was terminating
// while the drain channel had no reader capacity.
func (ms *Sink) DroppedOnShutdown() uint64 { return ms.droppedShutdown.Load() }

// Sink is TrySink with the outcome ignored.
func (ms *Sink) Sink(res dht.Result) { ms.TrySink(res) }

// TrySink never blocks. The address policy applies to every peer including
// the first; a hash that is already being leeched only gains peers.
func (ms *Sink) TrySink(res dht.Result) SinkStatus {
	infoHash := res.InfoHash()
	peerAddrs := res.PeerAddrs()
	if len(peerAddrs) == 0 {
		return SinkIgnored
	}

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.closed {
		return SinkClosed
	}
	// push only adds to an existing registration and never creates one, so a
	// leech finishing concurrently cannot leave an ownerless entry behind.
	if ms.incomingInfoHashes.push(infoHash, peerAddrs) {
		return SinkJoined
	}

	first := -1
	for i, a := range peerAddrs {
		if ms.incomingInfoHashes.isAllowed(a) {
			first = i
			break
		}
	}
	if first < 0 {
		return SinkIgnored
	}
	select {
	case ms.sem <- struct{}{}:
	default:
		return SinkBusy
	}
	// TrySink is serialised by ms.mu and only owners remove entries, so the
	// hash cannot have been registered since push reported it absent.
	token, _ := ms.incomingInfoHashes.register(infoHash)
	ms.incomingInfoHashes.push(infoHash, peerAddrs[first+1:])
	ms.wg.Add(1)
	go ms.run(infoHash, token, peerAddrs[first])
	return SinkStarted
}

// run owns one hash and its registration token: it tries the first peer, then
// the remaining candidates one at a time, until a leech succeeds, the
// candidates run out, or the sink is terminated. Its deferred release is the
// only removal of the registration.
func (ms *Sink) run(infoHash [20]byte, token uint64, peer net.TCPAddr) {
	defer ms.wg.Done()
	defer func() { <-ms.sem }()
	defer ms.incomingInfoHashes.release(infoHash, token)

	next := &peer
	attempts := 0
	began := time.Now()
	for next != nil && ms.ctx.Err() == nil {
		var result *Metadata
		var failure error
		leech := NewLeech(infoHash, next, ms.PeerID, LeechEventHandlers{
			OnSuccess: func(m Metadata) { result = &m },
			OnError:   func(_ [20]byte, err error) { failure = err },
		})
		leech.dialControl = ms.policy.ControlContext
		start := time.Now()
		leech.DoContext(ms.ctx, start.Add(ms.deadline))
		elapsed := time.Since(start)
		attempts++
		if result != nil {
			ms.outcomes.succeeded.Add(1)
			ms.emit(RetrievalEvent{Outcome: OutcomeSucceeded, Attempts: attempts, Size: len(leech.metadata), Elapsed: elapsed})
			ms.deliver(*result)
			return
		}
		if metadataTooDeep(failure) {
			ms.warnTooDeep(time.Now())
		}
		f := ClassifyAttempt(ms.ctx.Err() != nil, failure)
		if f.Kind == FailureCancelled {
			break
		}
		ms.outcomes.attempt(f)
		ms.outcomes.verification(f, failure)
		ms.emit(RetrievalEvent{Outcome: OutcomeAttemptFailed, Failure: f, Attempts: attempts, Elapsed: elapsed})
		next = ms.incomingInfoHashes.pop(infoHash, token)
	}
	if ms.ctx.Err() != nil {
		ms.outcomes.cancelled.Add(1)
		return
	}
	ms.outcomes.exhausted.Add(1)
	ms.emit(RetrievalEvent{Outcome: OutcomeExhausted, Attempts: attempts, Elapsed: time.Since(began)})
}

// deliver hands a result to the drain channel. It never blocks past
// termination: a result that cannot be handed over once the sink is
// terminating is counted and dropped.
func (ms *Sink) deliver(m Metadata) {
	select {
	case ms.drain <- m:
		return
	default:
	}
	select {
	case ms.drain <- m:
	case <-ms.ctx.Done():
		ms.droppedShutdown.Add(1)
	}
}

// Drain returns the result channel; it is closed by Terminate after every
// leech has returned.
func (ms *Sink) Drain() <-chan Metadata { return ms.drain }

// Terminate stops accepting work, cancels all leeches, waits for them and
// closes the drain channel. It is idempotent. Keep reading Drain while it
// runs to avoid dropping results that are still arriving.
func (ms *Sink) Terminate() {
	ms.mu.Lock()
	already := ms.closed
	ms.closed = true
	ms.mu.Unlock()
	if already {
		ms.wg.Wait()
		return
	}
	ms.cancel()
	ms.wg.Wait()
	close(ms.drain)
}
