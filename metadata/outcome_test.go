package metadata

import (
	"context"
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/netpolicy"
	"github.com/skobkin/magnetico-web/metadata/btconn"
)

func TestClassifyAttempt(t *testing.T) {
	t.Parallel()
	dl := fmt.Errorf("read %w", os.ErrDeadlineExceeded)
	cases := []struct {
		name      string
		cancelled bool
		err       error
		want      AttemptFailure
	}{
		{"refused", false, &AttemptError{Stage: StageConnect, Err: syscall.ECONNREFUSED}, AttemptFailure{FailureConnection, StageConnect, "refused"}},
		{"connect timeout stays a connection failure", false, &AttemptError{Stage: StageConnect, Err: dl}, AttemptFailure{FailureConnection, StageConnect, "deadline"}},
		{"egress refusal", false, &AttemptError{Stage: StageConnect, Err: netpolicy.ErrRefused}, AttemptFailure{FailureConnection, StageConnect, "denied"}},
		{"handshake eof", false, &AttemptError{Stage: StageHandshake, Err: io.EOF}, AttemptFailure{FailureHandshake, StageHandshake, "eof"}},
		{"handshake deadline", false, &AttemptError{Stage: StageHandshake, Err: dl}, AttemptFailure{FailureTimeout, StageHandshake, "deadline"}},
		{"extension handshake", false, &AttemptError{Stage: StageExtHandshake, Err: errors.New("ut_metadata is not an uint8")}, AttemptFailure{FailureHandshake, StageExtHandshake, "other"}},
		{"transfer deadline", false, &AttemptError{Stage: StageTransfer, Err: dl}, AttemptFailure{FailureTimeout, StageTransfer, "deadline"}},
		{"peer rejected", false, &AttemptError{Stage: StageTransfer, Cause: "peer_rejected", Err: errors.New("x")}, AttemptFailure{FailureProtocol, StageTransfer, "peer_rejected"}},
		{"verify", false, &AttemptError{Stage: StageVerify, Cause: "verify_failed", Err: errors.New("infohash mismatch")}, AttemptFailure{FailureProtocol, StageVerify, "verify_failed"}},
		{"cancelled wins", true, &AttemptError{Stage: StageTransfer, Err: net.ErrClosed}, AttemptFailure{FailureCancelled, StageTransfer, "closed"}},
		{"unstaged error", false, errors.New("x"), AttemptFailure{FailureProtocol, StageUnknown, "other"}},
	}
	for _, c := range cases {
		if got := ClassifyAttempt(c.cancelled, c.err); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

// The handshake wrapper keeps the message and lets the leech tell a failed
// connection from a failed handshake.
func TestDialStage(t *testing.T) {
	t.Parallel()
	he := &btconn.HandshakeError{Err: io.EOF}
	if dialStage(he) != StageHandshake || dialStage(syscall.ECONNREFUSED) != StageConnect {
		t.Fatal("dialStage misclassifies")
	}
	if he.Error() != io.EOF.Error() || !errors.Is(he, io.EOF) {
		t.Fatal("HandshakeError must keep the message and the chain")
	}
}

// testInfo is a valid single-file v1 info dictionary and its info hash.
func testInfo() ([]byte, [20]byte) {
	info := []byte("d6:lengthi12e4:name5:a.txt12:piece lengthi16384e6:pieces20:" + strings.Repeat("p", 20) + "e")
	return info, sha1.Sum(info)
}

// seeder is a minimal BitTorrent peer that serves (or rejects) the metadata
// of one torrent over BEP 9/10 after the encrypted handshake.
type seeder struct {
	ln     net.Listener
	info   []byte
	hash   [20]byte
	reject bool
}

func newSeeder(t *testing.T, reject bool) *seeder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	info, hash := testInfo()
	s := &seeder{ln: ln, info: info, hash: hash, reject: reject}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *seeder) addr() net.TCPAddr { return *s.ln.Addr().(*net.TCPAddr) }

func writeFrame(w io.Writer, payload []byte) error {
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(payload)))
	_, err := w.Write(append(l[:], payload...))
	return err
}

func readFrame(r io.Reader) ([]byte, error) {
	var l [4]byte
	if _, err := io.ReadFull(r, l[:]); err != nil {
		return nil, err
	}
	b := make([]byte, binary.BigEndian.Uint32(l[:]))
	_, err := io.ReadFull(r, b)
	return b, err
}

func (s *seeder) serve(raw net.Conn) {
	defer raw.Close()
	conn, _, _, _, _, err := btconn.Accept(raw, 5*time.Second,
		func(h [20]byte) []byte {
			if h == btconn.HashSKey(s.hash[:]) {
				return s.hash[:]
			}
			return nil
		},
		func(ih [20]byte) bool { return ih == s.hash },
		[8]byte{0, 0, 0, 0, 0, 0x10, 0, 0}, [20]byte{9})
	if err != nil {
		return
	}
	if _, err := readFrame(conn); err != nil { // the leech's extension handshake
		return
	}
	hs := fmt.Sprintf("d1:md11:ut_metadatai1ee13:metadata_sizei%dee", len(s.info))
	if writeFrame(conn, append([]byte{20, 0}, hs...)) != nil {
		return
	}
	if _, err := readFrame(conn); err != nil { // the piece request
		return
	}
	var msg []byte
	if s.reject {
		msg = append([]byte{20, 1}, "d8:msg_typei2e5:piecei0ee"...)
	} else {
		msg = append([]byte{20, 1}, fmt.Sprintf("d8:msg_typei1e5:piecei0e10:total_sizei%dee", len(s.info))...)
		msg = append(msg, s.info...)
	}
	_ = writeFrame(conn, msg)
	_, _ = io.Copy(io.Discard, conn)
}

// events collects the observer's events.
type events struct {
	mu  sync.Mutex
	evs []RetrievalEvent
}

func (e *events) add(ev RetrievalEvent) { e.mu.Lock(); e.evs = append(e.evs, ev); e.mu.Unlock() }
func (e *events) all() []RetrievalEvent {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]RetrievalEvent(nil), e.evs...)
}

func runSink(t *testing.T, deadline time.Duration, res *TestResult) (*Sink, *events) {
	t.Helper()
	ev := &events{}
	sink := NewSinkWithOptions(SinkOptions{Deadline: deadline, MaxPeersPerHash: 4, MaxActive: 4, Policy: loopbackPolicy, Observe: ev.add})
	if st := sink.TrySink(res); st != SinkStarted {
		t.Fatalf("TrySink = %v, want started", st)
	}
	return sink, ev
}

func waitIdle(t *testing.T, sink *Sink) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for sink.Active() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the leech did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSinkCountsSuccess(t *testing.T) {
	t.Parallel()
	s := newSeeder(t, false)
	sink, ev := runSink(t, 5*time.Second, &TestResult{infoHash: s.hash, peerAddrs: []net.TCPAddr{s.addr()}})
	select {
	case md := <-sink.Drain():
		if md.Name != "a.txt" {
			t.Fatalf("name = %q", md.Name)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no metadata delivered")
	}
	waitIdle(t, sink)
	sink.Terminate()
	if got := sink.Outcomes(); got != (RetrievalStats{Succeeded: 1}) {
		t.Fatalf("outcomes = %+v", got)
	}
	evs := ev.all()
	if len(evs) != 1 || evs[0].Outcome != OutcomeSucceeded || evs[0].Attempts != 1 || evs[0].Size != len(s.info) {
		t.Fatalf("events = %+v", evs)
	}
}

func TestSinkCountsFailuresByCategory(t *testing.T) {
	t.Parallel()
	closed := func() net.TCPAddr {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		a := *l.Addr().(*net.TCPAddr)
		l.Close()
		return a
	}
	hangup := func() net.TCPAddr {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				c.Close()
			}
		}()
		return *l.Addr().(*net.TCPAddr)
	}

	cases := []struct {
		name     string
		peer     func() (net.TCPAddr, [20]byte)
		deadline time.Duration
		want     RetrievalStats
		kind     FailureKind
	}{
		{"connection", func() (net.TCPAddr, [20]byte) { return closed(), [20]byte{1} }, 5 * time.Second,
			RetrievalStats{Exhausted: 1, Connection: 1}, FailureConnection},
		{"handshake", func() (net.TCPAddr, [20]byte) { return hangup(), [20]byte{2} }, 5 * time.Second,
			RetrievalStats{Exhausted: 1, Handshake: 1}, FailureHandshake},
		{"timeout", func() (net.TCPAddr, [20]byte) { return newStallPeer(t).addr(), [20]byte{3} }, 300 * time.Millisecond,
			RetrievalStats{Exhausted: 1, Timeout: 1}, FailureTimeout},
		{"protocol", func() (net.TCPAddr, [20]byte) { s := newSeeder(t, true); return s.addr(), s.hash }, 5 * time.Second,
			RetrievalStats{Exhausted: 1, Protocol: 1}, FailureProtocol},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			addr, hash := c.peer()
			sink, ev := runSink(t, c.deadline, &TestResult{infoHash: hash, peerAddrs: []net.TCPAddr{addr}})
			waitIdle(t, sink)
			sink.Terminate()
			if got := sink.Outcomes(); got != c.want {
				t.Fatalf("outcomes = %+v, want %+v", got, c.want)
			}
			evs := ev.all()
			if len(evs) != 2 || evs[0].Outcome != OutcomeAttemptFailed || evs[0].Failure.Kind != c.kind ||
				evs[1].Outcome != OutcomeExhausted || evs[1].Attempts != 1 {
				t.Fatalf("events = %+v", evs)
			}
		})
	}
}

// A leech cut short by Terminate is shutdown, not a peer failure.
func TestSinkCountsCancellation(t *testing.T) {
	t.Parallel()
	p := newStallPeer(t)
	sink, ev := runSink(t, time.Hour, &TestResult{infoHash: [20]byte{4}, peerAddrs: []net.TCPAddr{p.addr()}})
	deadline := time.Now().Add(5 * time.Second)
	for p.accepted() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sink.Terminate()
	if got := sink.Outcomes(); got != (RetrievalStats{Cancelled: 1}) {
		t.Fatalf("outcomes = %+v", got)
	}
	if evs := ev.all(); len(evs) != 0 {
		t.Fatalf("events = %+v, want none", evs)
	}
}

// Leech errors keep their historical text: only the type changed.
func TestLeechErrorKeepsMessage(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr)
	l.Close()
	var got error
	lc := NewLeech([20]byte{1}, addr, randomID(), LeechEventHandlers{
		OnSuccess: func(Metadata) {}, OnError: func(_ [20]byte, err error) { got = err },
	})
	lc.dialControl = loopbackPolicy.ControlContext
	lc.DoContext(context.Background(), time.Now().Add(2*time.Second))
	var ae *AttemptError
	if !errors.As(got, &ae) || ae.Stage != StageConnect || !strings.HasPrefix(got.Error(), "btconn.Dial dial tcp") {
		t.Fatalf("error = %#v (%v)", got, got)
	}
}
