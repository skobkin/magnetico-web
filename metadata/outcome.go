package metadata

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/skobkin/magnetico-web/bencode"
	"github.com/skobkin/magnetico-web/internal/netpolicy"
	"github.com/skobkin/magnetico-web/metadata/btconn"
)

// FailureKind classifies a failed metadata retrieval attempt from one peer.
// The categories are aggregate diagnostics; they never carry a peer address,
// an info hash or text received from the peer.
type FailureKind uint8

const (
	// FailureNone means the attempt did not fail.
	FailureNone FailureKind = iota
	// FailureConnection: no TCP connection was established (refused,
	// unreachable, reset, or refused by the egress policy). A connect that
	// timed out is a FailureTimeout.
	FailureConnection
	// FailureHandshake: the connection was established, but the BitTorrent
	// handshake (MSE/RC4 and the BitTorrent header) or the BEP 10 extension
	// handshake failed, for example because the peer closed the connection or
	// does not offer ut_metadata.
	FailureHandshake
	// FailureTimeout: the attempt timed out at any stage: the TCP connect
	// (the kernel gave up or the leech deadline expired), the handshakes, or
	// the transfer. RetrievalStats.TimeoutConnect counts the connect part.
	FailureTimeout
	// FailureProtocol: the handshake succeeded, but the metadata transfer
	// failed: the peer rejected the request, closed or reset the connection
	// during the transfer, sent malformed or out-of-range pieces, or the
	// assembled metadata failed verification.
	FailureProtocol
	// FailureCancelled: the sink was terminated while the attempt ran. It is
	// shutdown, not a peer failure.
	FailureCancelled
)

// String returns the stable lower-case name used in logs.
func (k FailureKind) String() string {
	switch k {
	case FailureNone:
		return "none"
	case FailureConnection:
		return "connection"
	case FailureHandshake:
		return "handshake"
	case FailureTimeout:
		return "timeout"
	case FailureProtocol:
		return "protocol"
	case FailureCancelled:
		return "cancelled"
	}
	return "unknown"
}

// Stage is the step of an attempt at which it failed.
type Stage uint8

const (
	StageUnknown Stage = iota
	// StageConnect is the TCP connection.
	StageConnect
	// StageHandshake is the MSE/RC4 and BitTorrent handshake.
	StageHandshake
	// StageExtHandshake is the BEP 10 extension handshake.
	StageExtHandshake
	// StageTransfer is requesting and receiving the metadata pieces.
	StageTransfer
	// StageVerify is the SHA-1 check and parsing of the assembled metadata.
	StageVerify
)

// String returns the stable lower-case name used in logs.
func (s Stage) String() string {
	switch s {
	case StageConnect:
		return "connect"
	case StageHandshake:
		return "bt_handshake"
	case StageExtHandshake:
		return "ext_handshake"
	case StageTransfer:
		return "transfer"
	case StageVerify:
		return "verify"
	}
	return "unknown"
}

// AttemptError is the error a leech reports through OnError. Error() is the
// historical message; Stage and Cause are controlled values for diagnostics.
type AttemptError struct {
	Stage Stage
	// Cause is a fixed token set at the call site when the stage alone is not
	// specific enough (for example "peer_rejected"); empty otherwise.
	Cause string
	Err   error
}

func (e *AttemptError) Error() string { return e.Err.Error() }
func (e *AttemptError) Unwrap() error { return e.Err }

// AttemptFailure is the classified outcome of one failed attempt.
type AttemptFailure struct {
	Kind  FailureKind
	Stage Stage
	// Cause is a token from a fixed vocabulary (see errCause); never text
	// received from the peer.
	Cause string
}

// ClassifyAttempt classifies an error reported by a leech. cancelled reports
// whether the sink was terminating, which wins over every other cause.
func ClassifyAttempt(cancelled bool, err error) AttemptFailure {
	var ae *AttemptError
	f := AttemptFailure{Kind: FailureProtocol, Stage: StageUnknown}
	if errors.As(err, &ae) {
		f.Stage = ae.Stage
		f.Cause = ae.Cause
	}
	if f.Cause == "" {
		f.Cause = errCause(err)
	}
	// A timeout wins over the stage, so that every attempt that ended on a
	// deadline (and held a leech slot until then) is counted as a timeout.
	switch {
	case cancelled:
		f.Kind = FailureCancelled
	case f.Cause == "deadline":
		f.Kind = FailureTimeout
	case f.Stage == StageConnect:
		f.Kind = FailureConnection
	case f.Stage == StageHandshake || f.Stage == StageExtHandshake:
		f.Kind = FailureHandshake
	}
	return f
}

// errCause maps an error chain to a fixed vocabulary.
func errCause(err error) string {
	var ne net.Error
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, netpolicy.ErrRefused):
		return "denied"
	case errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "deadline"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.ENETUNREACH):
		return "unreachable"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		return "reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	case errors.Is(err, net.ErrClosed):
		return "closed"
	}
	return "other"
}

// dialStage tells the TCP connection apart from the handshake that follows it.
func dialStage(err error) Stage {
	var he *btconn.HandshakeError
	if errors.As(err, &he) {
		return StageHandshake
	}
	return StageConnect
}

// RetrievalStats is a snapshot of the sink's retrieval outcome counters.
// Hash-level outcomes count each info hash once; attempt failures count each
// peer that was tried and failed.
type RetrievalStats struct {
	// Succeeded: hashes whose metadata was retrieved and verified.
	Succeeded uint64
	// Exhausted: hashes for which every candidate peer failed.
	Exhausted uint64
	// Cancelled: hashes abandoned because the sink was terminated.
	Cancelled uint64

	// Attempt failures by category (FailureKind). The four are disjoint.
	Connection uint64
	Handshake  uint64
	Timeout    uint64
	Protocol   uint64
	// TimeoutConnect is the part of Timeout that ended before the TCP
	// connection was established (stage connect). It is included in Timeout.
	TimeoutConnect uint64

	// Verify splits the attempts that failed verification by reason.
	Verify VerifyRejections
}

// VerifyRejections counts the attempts whose metadata was transferred and then
// refused, by reason (#89). They are attempts, not hashes: the same bad
// metadata fetched from several peers counts once for each.
type VerifyRejections struct {
	InfohashMismatch uint64 // the bytes are not those of the info hash
	TooDeep          uint64 // nesting deeper than MaxNestingDepth
	Decode           uint64 // not a decodable info dictionary
	V2Only           uint64 // BEP 52 without a v1 layer
	Pieces           uint64 // pieces, piece length and file lengths at odds

	HybridPaddingOnly     uint64
	HybridSingleFileShape uint64
	HybridEmptyNode       uint64
	HybridFilesMismatch   uint64
	HybridLayout          uint64
	HybridPieceLength     uint64
	HybridNoLength        uint64
	HybridFileWithEntries uint64

	NoFiles uint64 // nothing left to persist
	Other   uint64
}

// count adds the rejection err stands for.
func (v *VerifyRejections) count(err error) {
	var (
		mismatch *hybridMismatchError
		decode   decodeError
	)
	switch {
	case errors.Is(err, errInfohashMismatch):
		v.InfohashMismatch++
	case errors.Is(err, bencode.ErrNestingTooDeep):
		v.TooDeep++
	case errors.As(err, &decode):
		v.Decode++
	case errors.Is(err, ErrV2OnlyUnsupported):
		v.V2Only++
	case errors.Is(err, errPiecesLength), errors.Is(err, errNonPositivePieceLength), errors.Is(err, errPieceCount):
		v.Pieces++
	case errors.As(err, &mismatch):
		switch mismatch.reason {
		case hybridPaddingOnly:
			v.HybridPaddingOnly++
		case hybridSingleFileShape:
			v.HybridSingleFileShape++
		case hybridEmptyNode:
			v.HybridEmptyNode++
		case hybridFilesMismatch:
			v.HybridFilesMismatch++
		case hybridLayout:
			v.HybridLayout++
		case hybridPieceLength:
			v.HybridPieceLength++
		case hybridNoLength:
			v.HybridNoLength++
		case hybridFileWithEntries:
			v.HybridFileWithEntries++
		}
	case errors.Is(err, errNoFiles):
		v.NoFiles++
	default:
		v.Other++
	}
}

type retrievalCounters struct {
	succeeded, exhausted, cancelled          atomic.Uint64
	connection, handshake, timeout, protocol atomic.Uint64
	timeoutConnect                           atomic.Uint64

	verifyMu sync.Mutex
	verify   VerifyRejections
}

// verification counts the reason of an attempt that failed verification; err is
// the failure f classifies.
func (c *retrievalCounters) verification(f AttemptFailure, err error) {
	if f.Stage != StageVerify || f.Kind != FailureProtocol {
		return
	}
	c.verifyMu.Lock()
	defer c.verifyMu.Unlock()
	c.verify.count(err)
}

func (c *retrievalCounters) rejections() VerifyRejections {
	c.verifyMu.Lock()
	defer c.verifyMu.Unlock()
	return c.verify
}

func (c *retrievalCounters) attempt(f AttemptFailure) {
	switch f.Kind {
	case FailureConnection:
		c.connection.Add(1)
	case FailureHandshake:
		c.handshake.Add(1)
	case FailureTimeout:
		c.timeout.Add(1)
		if f.Stage == StageConnect {
			c.timeoutConnect.Add(1)
		}
	case FailureProtocol:
		c.protocol.Add(1)
	}
}

func (c *retrievalCounters) snapshot() RetrievalStats {
	return RetrievalStats{
		Verify:    c.rejections(),
		Succeeded: c.succeeded.Load(), Exhausted: c.exhausted.Load(), Cancelled: c.cancelled.Load(),
		Connection: c.connection.Load(), Handshake: c.handshake.Load(),
		Timeout: c.timeout.Load(), Protocol: c.protocol.Load(),
		TimeoutConnect: c.timeoutConnect.Load(),
	}
}

// RetrievalOutcome is the kind of a RetrievalEvent.
type RetrievalOutcome uint8

const (
	// OutcomeAttemptFailed: one peer was tried and failed (Failure is set).
	OutcomeAttemptFailed RetrievalOutcome = iota + 1
	// OutcomeSucceeded: the metadata of a hash was retrieved.
	OutcomeSucceeded
	// OutcomeExhausted: every candidate peer of a hash failed.
	OutcomeExhausted
)

// RetrievalEvent is reported to SinkOptions.Observe. It carries counts and
// controlled tokens only: no info hash, peer address or peer-supplied text.
type RetrievalEvent struct {
	Outcome RetrievalOutcome
	Failure AttemptFailure // OutcomeAttemptFailed only
	// Attempts is the number of peers tried for the hash so far.
	Attempts int
	// Size is the metadata size in bytes (OutcomeSucceeded only).
	Size int
	// Elapsed is the duration of the attempt that failed or succeeded; for
	// OutcomeExhausted, the time spent on the hash across all its attempts.
	Elapsed time.Duration
}
