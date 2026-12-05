package trackercheck

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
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

// oneSend makes the first retransmission wait as long as the whole probe, so
// that the number of requests does not depend on how fast the reply arrives.
func oneSend(p *Prober) *Prober {
	p.udpWait = p.timeout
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
	r := oneSend(loopbackProber(2*time.Second)).Probe(context.Background(), u)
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
	// No third request however late the second is answered: it would be due
	// three waits after the first, past the timeout.
	p := loopbackProber(2500 * time.Millisecond)
	p.udpWait = time.Second
	r := p.Probe(context.Background(), u)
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
	// The remote message is not kept (it is the remote side's text).
	if r.Outcome != OK || r.Detail != "the tracker answered with a BEP 15 error response" {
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
	// The tracker's goroutine may still be reading the last datagrams.
	for deadline := time.Now().Add(10 * time.Second); count.Load() < udpMaxSends && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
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

// Go's resolver does not convert an IDN host name to punycode, so a UDP URL
// with a non-ASCII host is a deterministic invalid URL, not a DNS error to
// retry. Nothing is resolved or sent, and the detail does not echo the host.
func TestUDPNonASCIIHostIsInvalid(t *testing.T) {
	p := loopbackProber(time.Second)
	p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		t.Error("the host name was resolved")
		return nil, nil
	}
	for _, raw := range []string{"udp://трекер.рф:1337/announce", "udp://%D1%82.example:1337/announce"} {
		r := p.Probe(context.Background(), raw)
		if r.Outcome != Invalid || r.Detail != "non-ASCII host name; store it as punycode (xn--...)" || r.Outcome.Transient() {
			t.Errorf("%s: result %+v", raw, r)
		}
	}
}

// A port that url.Parse accepts but no socket can use is a deterministic
// invalid URL, not a connection failure to retry.
func TestOutOfRangePortsAreInvalid(t *testing.T) {
	for _, u := range []string{"udp://127.0.0.1:99999/announce", "http://127.0.0.1:70000/announce", "https://127.0.0.1:0/announce"} {
		if r := loopbackProber(time.Second).Probe(context.Background(), u); r.Outcome != Invalid {
			t.Fatalf("%s: result %+v", u, r)
		}
	}
}

// An answer to an earlier transmission is timed from that transmission, not
// from the latest one.
func TestUDPLateAnswerIsTimedFromItsRequest(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 64)
		for n := 1; ; n++ {
			m, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if n == 1 { // answered after the second transmission (100 ms) went out
				reply := connectReply(append([]byte(nil), buf[:m]...))
				time.AfterFunc(250*time.Millisecond, func() { _, _ = pc.WriteTo(reply, addr) })
			}
		}
	}()
	r := loopbackProber(2*time.Second).Probe(context.Background(), "udp://"+pc.LocalAddr().String()+"/announce")
	if r.Outcome != OK || r.Latency < 240*time.Millisecond {
		t.Fatalf("result %+v: the answer to the first request was timed from a later one", r)
	}
}

// When the host name has an IPv6 and an IPv4 address, a silent or refused
// IPv6 path does not hide a tracker that answers over IPv4.
func TestUDPFallsBackToTheOtherAddressFamily(t *testing.T) {
	u, count := udpTracker(t, func(_ int32, req []byte) [][]byte { return [][]byte{connectReply(req)} })
	pu, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	// A silent listener on the IPv6 loopback, where available (otherwise the
	// IPv6 dial or send fails, which falls back as well).
	if pc, err := net.ListenPacket("udp6", "[::1]:"+pu.Port()); err == nil {
		t.Cleanup(func() { _ = pc.Close() })
	}
	p := oneSend(loopbackProber(2 * time.Second))
	var hosts []string
	p.lookup = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		hosts = append(hosts, network+" "+host)
		return []netip.Addr{netip.MustParseAddr("::1"), netip.MustParseAddr("::1"), netip.MustParseAddr("127.0.0.1")}, nil
	}
	r := p.Probe(context.Background(), "udp://tracker.test:"+pu.Port()+"/announce")
	if r.Outcome != OK || count.Load() != 1 || len(hosts) != 1 || hosts[0] != "ip tracker.test" {
		t.Fatalf("result %+v after %d IPv4 requests, lookups %v", r, count.Load(), hosts)
	}
}

// denyingProber returns a prober whose policy allows everything but the
// listed loopback addresses, and whose resolver returns addrs for any host.
func denyingProber(timeout time.Duration, addrs []netip.Addr, denied ...string) *Prober {
	var deny []netip.Prefix
	for _, d := range denied {
		deny = append(deny, netip.MustParsePrefix(d))
	}
	p := newProber(netpolicy.New(netpolicy.Options{AllowNonGlobal: true, Deny: deny}), timeout)
	p.udpWait = 100 * time.Millisecond
	p.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return addrs, nil }
	return p
}

// listenLoopback2 serves BEP 15 on 127.0.0.2 and returns its port and the
// request counter.
func listenLoopback2(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.2:0")
	if err != nil {
		t.Skipf("no 127.0.0.2 on this host: %v", err)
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
			count.Add(1)
			_, _ = pc.WriteTo(connectReply(buf[:n]), addr)
		}
	}()
	_, port, _ := net.SplitHostPort(pc.LocalAddr().String())
	return port, &count
}

// A refused address in front of an allowed one does not hide the allowed
// one: the policy is applied before the first address of a family is picked.
func TestUDPSkipsAddressesThePolicyRefuses(t *testing.T) {
	port, count := listenLoopback2(t)
	p := oneSend(denyingProber(2*time.Second, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}, "127.0.0.1/32"))
	r := p.Probe(context.Background(), "udp://tracker.test:"+port+"/announce")
	if r.Outcome != OK || count.Load() != 1 {
		t.Fatalf("result %+v after %d requests", r, count.Load())
	}
}

// When the policy refuses every address the result is "refused" and nothing
// is sent.
func TestUDPAllAddressesRefusedIsRefused(t *testing.T) {
	port, count := listenLoopback2(t)
	p := denyingProber(2*time.Second, []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.2")}, "127.0.0.0/24")
	r := p.Probe(context.Background(), "udp://tracker.test:"+port+"/announce")
	if r.Outcome != Refused || r.Detail != refusedResult.Detail {
		t.Fatalf("result %+v", r)
	}
	time.Sleep(100 * time.Millisecond)
	if count.Load() != 0 {
		t.Fatalf("the fake tracker received %d datagrams", count.Load())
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
		{http.StatusBadRequest, "d14:failure reason17:invalid info_hashe", "HTTP 400 with a bencoded failure reason"},
		{http.StatusOK, "d8:intervali1800ee", "HTTP 200 with a bencoded dictionary"},
		{http.StatusOK, "d8:intervali1800ee\n", "HTTP 200 with a bencoded dictionary"}, // trailing bytes are tolerated
	}
	for _, c := range cases {
		var gotUA, gotQuery, gotURI string
		u := httpTracker(t, func(w http.ResponseWriter, r *http.Request) {
			gotUA, gotQuery, gotURI = r.UserAgent(), r.URL.RawQuery, r.RequestURI
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(c.body))
		})
		r := loopbackProber(2*time.Second).Probe(context.Background(), u)
		if r.Outcome != OK || r.Detail != c.detail || r.Latency <= 0 {
			t.Fatalf("%q: result %+v", c.body, r)
		}
		// No parameters, but an empty query: opentracker refuses an announce
		// request without '?' with an HTML page.
		if !strings.HasPrefix(gotUA, "magnetico-web/") || gotQuery != "" || gotURI != "/announce?" {
			t.Fatalf("request: user agent %q, query %q, request URI %q", gotUA, gotQuery, gotURI)
		}
	}
}

// A dictionary whose keys are not sorted, or repeat, is still a tracker's
// answer (clients accept such replies).
func TestHTTPUnsortedDictionariesMeanATracker(t *testing.T) {
	for body, detail := range map[string]string{
		"d8:intervali1800e14:failure reason17:invalid info_hashe":     "HTTP 400 with a bencoded failure reason",
		"d14:failure reason1:a14:failure reason1:be":                  "HTTP 400 with a bencoded failure reason",
		"d5:peersld4:porti1e2:ip3:abcee8:intervali9ee":                "HTTP 400 with a bencoded dictionary",
		"d14:failure reason17:invalid info_hash8:intervali1800ee\r\n": "HTTP 400 with a bencoded failure reason",
	} {
		u := httpTracker(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(body))
		})
		if r := loopbackProber(2*time.Second).Probe(context.Background(), u); r.Outcome != OK || r.Detail != detail {
			t.Fatalf("%q: result %+v", body, r)
		}
	}
}

func TestHTTPOtherRepliesAreNotATracker(t *testing.T) {
	for name, body := range map[string]string{
		"html":     "<html><body>502 Bad Gateway</body></html>",
		"list":     "li1ee",
		"empty":    "",
		"oversize": "d4:junk" + fmt.Sprint(maxBody) + ":" + strings.Repeat("x", maxBody) + "e",
		// Text that merely starts like an empty dictionary ("de…").
		"default backend": "default backend - 404",
		"denied":          "denied",
		"trailing junk":   "d8:intervali1800eejunk",
		"singleton list":  "ld14:failure reason1:xee",
		"deep nesting":    strings.Repeat("l", 1000) + strings.Repeat("e", 1000),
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

// An https:// URL on a plain-HTTP port is a failed handshake, not an
// unexpected error; a certificate the client does not trust is named apart.
// The fixed details never echo the URL or host.
func TestHTTPSFailuresAreConnectErrors(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(plain.Close)
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0) // the expected handshake failure
	tlsSrv.StartTLS()
	t.Cleanup(tlsSrv.Close)
	cases := []struct {
		name, url, detail string
	}{
		{"plain HTTP port", "https://" + plain.Listener.Addr().String() + "/announce", "TLS handshake failed (not an HTTPS server?)"},
		{"untrusted certificate", tlsSrv.URL + "/announce", "the TLS certificate was not accepted"},
	}
	for _, c := range cases {
		r := loopbackProber(2*time.Second).Probe(context.Background(), c.url)
		if r.Outcome != ConnectError || r.Detail != c.detail {
			t.Errorf("%s: result %+v, want %s %q", c.name, r, ConnectError, c.detail)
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
		{&url.Error{Op: "Get", URL: secret, Err: errors.New("http: server gave HTTP response to HTTPS client")}, ConnectError},
		{&url.Error{Op: "Get", URL: secret, Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}, ConnectError},
		{&url.Error{Op: "Get", URL: secret, Err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}}, ConnectError},
		{errors.New(secret), Error},
	}
	for _, c := range cases {
		r := classify(c.err)
		if r.Outcome != c.want || r.Detail == "" || strings.Contains(r.Detail, "private") {
			t.Fatalf("%v: result %+v, want %s", c.err, r, c.want)
		}
	}
}

// allOutcomes lists every outcome, in the order of the schema's CHECK.
var allOutcomes = []Outcome{OK, NotTracker, Timeout, DNSError, ConnectError, Refused, Invalid, Unsupported, Error}

func TestOutcomeClasses(t *testing.T) {
	for _, o := range allOutcomes {
		final := o == OK || o == Refused || o == Invalid || o == Unsupported
		if o.Transient() == final {
			t.Errorf("%s: transient %v", o, o.Transient())
		}
	}
}

func TestDetailIsClipped(t *testing.T) {
	long := strings.Repeat("é", 3*MaxDetail)
	if got := clipDetail(long); len([]rune(got)) != MaxDetail {
		t.Fatalf("clipped to %d runes", len([]rune(got)))
	}
}

// The probe never sends announce parameters, whether the stored URL carries
// them or a redirect target does; other query components (a private
// tracker's passkey) are kept as written.
func TestHTTPAnnounceParametersAreNeverSent(t *testing.T) {
	cases := []struct{ stored, want string }{
		{"/announce", "/announce?"},
		{"/announce?info_hash=%AA%BB&peer_id=-XX0001-&port=6881&uploaded=0&downloaded=0&left=0&event=started&compact=1", "/announce?"},
		{"/announce?passkey=abc%2Fdef&Info_Hash=x&numwant=50&uk=1", "/announce?passkey=abc%2Fdef&uk=1"},
		{"/a/abc123/announce?%69nfo_hash=x&key=k&trackerid=t", "/a/abc123/announce?"},
	}
	for _, c := range cases {
		var got string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.RequestURI
			_, _ = w.Write([]byte("d14:failure reason3:note"))
		}))
		r := loopbackProber(2*time.Second).Probe(context.Background(), srv.URL+c.stored)
		srv.Close()
		if r.Outcome != OK || got != c.want {
			t.Errorf("%s: sent %q (want %q), result %+v", c.stored, got, c.want, r)
		}
	}

	// A redirect target with announce parameters gets them removed as well.
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.RequestURI)
		if r.URL.Path == "/announce" {
			http.Redirect(w, r, "/next?passkey=p1&info_hash=%AA&peer_id=x&port=1", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("d14:failure reason3:note"))
	}))
	defer srv.Close()
	if r := loopbackProber(2*time.Second).Probe(context.Background(), srv.URL+"/announce?passkey=p0"); r.Outcome != OK {
		t.Fatalf("redirect: result %+v", r)
	}
	if strings.Join(requests, " ") != "/announce?passkey=p0 /next?passkey=p1" {
		t.Fatalf("redirect: requests %q", requests)
	}
}

// What a tracker sends back is not stored: a failure reason or an error
// response may echo the request, passkey included.
func TestRemoteTextIsNeverInTheDetail(t *testing.T) {
	const secret = "passkey-0123456789abcdef"
	u := httpTracker(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("d14:failure reason" + strconv.Itoa(len("unknown "+secret)) + ":unknown " + secret + "e"))
	})
	if r := loopbackProber(2*time.Second).Probe(context.Background(), u+"?passkey="+secret); r.Outcome != OK || strings.Contains(r.Detail, secret) {
		t.Fatalf("HTTP: result %+v", r)
	}
	udp, _ := udpTracker(t, func(_ int32, req []byte) [][]byte {
		out := make([]byte, 8, 64)
		binary.BigEndian.PutUint32(out[0:4], actionError)
		copy(out[4:8], req[12:16])
		return [][]byte{append(out, "unknown "+secret...)}
	})
	if r := loopbackProber(2*time.Second).Probe(context.Background(), udp); r.Outcome != OK || strings.Contains(r.Detail, secret) {
		t.Fatalf("UDP: result %+v", r)
	}
}

// A redirect never carries a Referer: the previous URL may hold a passkey,
// in its path or its query, and the target may be another host.
func TestHTTPRedirectsSendNoReferer(t *testing.T) {
	var referers []string
	var final string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referers = append(referers, r.Referer())
		switch r.URL.Path {
		case "/announce/secretkey":
			http.Redirect(w, r, "/hop?passkey=secret2", http.StatusMovedPermanently)
		case "/hop":
			http.Redirect(w, r, final, http.StatusTemporaryRedirect)
		default:
			_, _ = w.Write([]byte("d14:failure reason3:note"))
		}
	}))
	defer srv.Close()
	final = srv.URL + "/final" // an absolute target, as to another host
	if r := loopbackProber(2*time.Second).Probe(context.Background(), srv.URL+"/announce/secretkey?passkey=secret1"); r.Outcome != OK {
		t.Fatalf("result %+v", r)
	}
	if len(referers) != 3 || strings.Join(referers, "") != "" {
		t.Fatalf("referers %q", referers)
	}
}
