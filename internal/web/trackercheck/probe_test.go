package trackercheck

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/netpolicy"
)

// Every probe test talks to a fake tracker on loopback only (web-v1 §12.13:
// no public BitTorrent traffic from a development machine or CI).

func loopbackProber(timeout time.Duration) *Prober {
	p := newProber(netpolicy.New(netpolicy.Options{AllowNonGlobal: true}), timeout)
	p.udpWait = 100 * time.Millisecond
	return p
}

// udpTracker serves BEP 15 on 127.0.0.1; reply returns the datagrams to send
// back for the n-th request (counting from 1). It returns the announce URL
// and the request counter.
func udpTracker(t *testing.T, reply func(n int32, req []byte) [][]byte) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	var count atomic.Int32
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req := append([]byte(nil), buf[:n]...)
			for _, d := range reply(count.Add(1), req) {
				_, _ = pc.WriteTo(d, addr)
			}
		}
	}()
	return "udp://" + pc.LocalAddr().String() + "/announce", &count
}

func connectReply(req []byte) []byte {
	out := make([]byte, 16)
	binary.BigEndian.PutUint32(out[0:4], actionConnect)
	copy(out[4:8], req[12:16])
	binary.BigEndian.PutUint64(out[8:16], 0x1122334455667788)
	return out
}

func validConnect(t *testing.T, req []byte) {
	t.Helper()
	if len(req) != 16 || binary.BigEndian.Uint64(req[0:8]) != udpProtocolID || binary.BigEndian.Uint32(req[8:12]) != actionConnect {
		t.Errorf("not a BEP 15 connect request: %x", req)
	}
}

func TestUDPConnectAnswered(t *testing.T) {
	u, count := udpTracker(t, func(_ int32, req []byte) [][]byte {
		validConnect(t, req)
		return [][]byte{connectReply(req)}
	})
	r := loopbackProber(2*time.Second).Probe(context.Background(), u)
	if r.Outcome != OK || r.Latency <= 0 || count.Load() != 1 {
		t.Fatalf("result %+v after %d requests", r, count.Load())
	}
}

func TestUDPRetransmitsAfterALostDatagram(t *testing.T) {
	u, count := udpTracker(t, func(n int32, req []byte) [][]byte {
		if n == 1 {
			return nil // lost
		}
		return [][]byte{connectReply(req)}
	})
	r := loopbackProber(2*time.Second).Probe(context.Background(), u)
	if r.Outcome != OK || count.Load() != 2 {
		t.Fatalf("result %+v after %d requests", r, count.Load())
	}
}

func TestUDPErrorReplyStillMeansATracker(t *testing.T) {
	u, _ := udpTracker(t, func(_ int32, req []byte) [][]byte {
		out := make([]byte, 8, 64)
		binary.BigEndian.PutUint32(out[0:4], actionError)
		copy(out[4:8], req[12:16])
		return [][]byte{append(out, "go away\x00\x1b[31m"...)}
	})
	r := loopbackProber(2*time.Second).Probe(context.Background(), u)
	if r.Outcome != OK || !strings.Contains(r.Detail, "go away") || strings.ContainsAny(r.Detail, "\x00\x1b") {
		t.Fatalf("result %+v", r)
	}
}

func TestUDPSilenceIsATimeout(t *testing.T) {
	u, count := udpTracker(t, func(int32, []byte) [][]byte { return nil })
	start := time.Now()
	r := loopbackProber(time.Second).Probe(context.Background(), u)
	if r.Outcome != Timeout || r.Latency != 0 {
		t.Fatalf("result %+v", r)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the probe took %v, beyond its timeout", took)
	}
	if count.Load() != udpMaxSends {
		t.Fatalf("%d requests, want %d", count.Load(), udpMaxSends)
	}
}

func TestUDPForeignRepliesAreNotATracker(t *testing.T) {
	u, _ := udpTracker(t, func(_ int32, req []byte) [][]byte {
		bad := connectReply(req)
		bad[4] ^= 0xff // another transaction id
		return [][]byte{bad, []byte("hello")}
	})
	r := loopbackProber(time.Second).Probe(context.Background(), u)
	if r.Outcome != NotTracker {
		t.Fatalf("result %+v", r)
	}
}

func TestUDPClosedPortIsAConnectError(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := pc.LocalAddr().String()
	_ = pc.Close()
	r := loopbackProber(2*time.Second).Probe(context.Background(), "udp://"+addr+"/announce")
	// Linux reports the ICMP port unreachable as ECONNREFUSED on the
	// connected socket; a system that drops it gives a timeout instead.
	if r.Outcome != ConnectError && r.Outcome != Timeout {
		t.Fatalf("result %+v", r)
	}
}

func TestUDPWithoutAPortIsInvalid(t *testing.T) {
	r := loopbackProber(time.Second).Probe(context.Background(), "udp://tracker.example.org/announce")
	if r.Outcome != Invalid {
		t.Fatalf("result %+v", r)
	}
}

// The production policy refuses a loopback tracker before any datagram is
// sent.
func TestDefaultPolicyRefusesNonGlobalAddresses(t *testing.T) {
	u, count := udpTracker(t, func(_ int32, req []byte) [][]byte { return [][]byte{connectReply(req)} })
	hits := atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	p := NewProber()
	for _, target := range []string{u, srv.URL + "/announce"} {
		if r := p.Probe(context.Background(), target); r.Outcome != Refused {
			t.Fatalf("%s: result %+v", target, r)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if count.Load() != 0 || hits.Load() != 0 {
		t.Fatalf("the fake trackers received %d datagrams and %d requests", count.Load(), hits.Load())
	}
}

func httpTracker(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL + "/announce"
}

func TestHTTPBencodedRepliesMeanATracker(t *testing.T) {
	cases := []struct {
		status int
		body   string
		detail string
	}{
		{http.StatusBadRequest, "d14:failure reason17:invalid info_hashe", "HTTP 400, failure reason: invalid info_hash"},
		{http.StatusOK, "d8:intervali1800ee", "HTTP 200"},
		{http.StatusOK, "d8:intervali1800ee\n", "HTTP 200"}, // trailing bytes are tolerated
	}
	for _, c := range cases {
		var gotUA, gotQuery string
		u := httpTracker(t, func(w http.ResponseWriter, r *http.Request) {
			gotUA, gotQuery = r.UserAgent(), r.URL.RawQuery
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		})
		r := loopbackProber(2*time.Second).Probe(context.Background(), u)
		if r.Outcome != OK || r.Detail != c.detail || r.Latency <= 0 {
			t.Fatalf("%q: result %+v", c.body, r)
		}
		if !strings.HasPrefix(gotUA, "magnetico-web/") || gotQuery != "" {
			t.Fatalf("request: user agent %q, query %q", gotUA, gotQuery)
		}
	}
}

func TestHTTPOtherRepliesAreNotATracker(t *testing.T) {
	for name, body := range map[string]string{
		"html":     "<html><body>502 Bad Gateway</body></html>",
		"list":     "li1ee",
		"empty":    "",
		"oversize": "d4:junk" + fmt.Sprint(maxBody) + ":" + strings.Repeat("x", maxBody) + "e",
	} {
		u := httpTracker(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) })
		if r := loopbackProber(2*time.Second).Probe(context.Background(), u); r.Outcome != NotTracker {
			t.Fatalf("%s: result %+v", name, r)
		}
	}
}

func TestHTTPSlowServerIsATimeout(t *testing.T) {
	u := httpTracker(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	start := time.Now()
	r := loopbackProber(300*time.Millisecond).Probe(context.Background(), u)
	if r.Outcome != Timeout || time.Since(start) > 3*time.Second {
		t.Fatalf("result %+v after %v", r, time.Since(start))
	}
}

func TestHTTPRedirectsAreCheckedAgainstThePolicy(t *testing.T) {
	// A redirect to a denied address is refused at the dial, like the first
	// request would be.
	denied := netip.MustParsePrefix("127.0.0.2/32")
	p := newProber(netpolicy.New(netpolicy.Options{AllowNonGlobal: true, Deny: []netip.Prefix{denied}}), 2*time.Second)
	u := httpTracker(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.2:9/announce", http.StatusFound)
	})
	if r := p.Probe(context.Background(), u); r.Outcome != Refused {
		t.Fatalf("result %+v", r)
	}

	loop := httpTracker(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.String(), http.StatusFound)
	})
	if r := loopbackProber(2*time.Second).Probe(context.Background(), loop); r.Outcome != NotTracker || r.Detail != "too many redirects" {
		t.Fatalf("redirect loop: result %+v", r)
	}
}

func TestWebSocketTrackersAreNotChecked(t *testing.T) {
	for _, u := range []string{"wss://tracker.example.org/announce", "WS://tracker.example.org:8000"} {
		if r := NewProber().Probe(context.Background(), u); r.Outcome != Unsupported {
			t.Fatalf("%s: result %+v", u, r)
		}
	}
}

func TestClassifyNamesTheCauseWithoutTheErrorText(t *testing.T) {
	secret := "https://private.example.org/0123456789abcdef/announce"
	cases := []struct {
		err  error
		want Outcome
	}{
		{&url.Error{Op: "Get", URL: secret, Err: &net.DNSError{Err: "no such host", Name: "private.example.org", IsNotFound: true}}, DNSError},
		{&net.DNSError{Err: "timeout", IsTimeout: true}, DNSError},
		{&url.Error{Op: "Get", URL: secret, Err: fmt.Errorf("dial: %w", netpolicy.ErrRefused)}, Refused},
		{&url.Error{Op: "Get", URL: secret, Err: context.DeadlineExceeded}, Timeout},
		{&net.OpError{Op: "dial", Err: errors.New("weird")}, ConnectError},
		{errors.New(secret), Error},
	}
	for _, c := range cases {
		r := classify(c.err)
		if r.Outcome != c.want || r.Detail == "" || strings.Contains(r.Detail, "private") {
			t.Fatalf("%v: result %+v, want %s", c.err, r, c.want)
		}
	}
}

func TestOutcomeClasses(t *testing.T) {
	for _, o := range Outcomes {
		final := o == OK || o == Refused || o == Invalid || o == Unsupported
		if o.Transient() == final {
			t.Errorf("%s: transient %v", o, o.Transient())
		}
		if o.Failure() != (o != OK && o != Unsupported) {
			t.Errorf("%s: failure %v", o, o.Failure())
		}
	}
}

func TestDetailIsPrintableAndClipped(t *testing.T) {
	long := strings.Repeat("é", 3*MaxDetail)
	if got := clipDetail(printable([]byte(long))); len([]rune(got)) != MaxDetail {
		t.Fatalf("clipped to %d runes", len([]rune(got)))
	}
	if got := printable([]byte("a\tb\n\x00c\xff")); got != "a b ?c?" {
		t.Fatalf("printable = %q", got)
	}
}
