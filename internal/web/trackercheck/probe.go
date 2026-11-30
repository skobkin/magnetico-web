// Package trackercheck checks whether the trackers of the public tracker list
// answer (issue #74, web-v1 §8.3.6): one protocol handshake per tracker, never
// an announce for a real torrent. UDP trackers get the BEP 15 connect request
// (at the first IPv6 and the first IPv4 address); HTTP(S) trackers get a GET of
// the announce URL without announce parameters (any info_hash, peer_id, port
// and the like in the stored URL or a redirect target is removed; other
// query components, such as a private tracker's passkey, are kept; an empty
// query, "?", is sent when none is left), to which a tracker answers with a
// bencoded dictionary (normally a "failure reason").
// WebSocket trackers are not checked. Every connection goes through the egress
// policy (internal/netpolicy), so a tracker that resolves to a private,
// loopback or otherwise non-global address is refused without a packet.
//
// This is the only BitTorrent-related traffic of the web service; the DHT and
// the peer wire protocol stay in the crawler.
package trackercheck

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/skobkin/magnetico-web/bencode"
	"github.com/skobkin/magnetico-web/internal/buildinfo"
	"github.com/skobkin/magnetico-web/internal/netpolicy"
)

// Outcome classifies one probe. The values are stored in
// magnetico_web.tracker_status.outcome (a CHECK lists them).
type Outcome string

const (
	OK           Outcome = "ok"            // the tracker answered the handshake
	NotTracker   Outcome = "not_tracker"   // something answered, but not as a tracker
	Timeout      Outcome = "timeout"       // no answer within the probe timeout
	DNSError     Outcome = "dns_error"     // the host name could not be resolved
	ConnectError Outcome = "connect_error" // refused, reset, unreachable, TLS failure
	Refused      Outcome = "refused"       // the egress policy refused the address
	Invalid      Outcome = "invalid"       // the URL cannot be probed (e.g. a UDP URL without a port)
	Unsupported  Outcome = "unsupported"   // ws:// and wss:// are not checked
	Error        Outcome = "error"         // anything else
)

// Transient reports whether another attempt may give a different outcome.
// Deterministic outcomes (refused, invalid, unsupported) and OK are final.
func (o Outcome) Transient() bool {
	switch o {
	case NotTracker, Timeout, DNSError, ConnectError, Error:
		return true
	}
	return false
}

// Result is the outcome of one probe (or, from Runner.Check, of the last
// attempt of a run).
type Result struct {
	Outcome Outcome
	// Latency is the time from the request that was answered to its answer;
	// zero when nothing answered.
	Latency time.Duration
	// Detail is a short, classified explanation (at most MaxDetail runes):
	// fixed text and numbers only. It never contains the tracker URL or text
	// the remote side sent (a private tracker's passkey may sit in the URL,
	// and a failure message may echo it).
	Detail string
	// Attempts is the number of probes the run made (Runner.Check only).
	Attempts int
}

// refusedResult is the result for an address the egress policy refuses.
var refusedResult = Result{Outcome: Refused, Detail: "the address is refused by the egress policy (not globally reachable)"}

// Probe limits.
const (
	DefaultTimeout = 15 * time.Second
	MaxDetail      = 200
	maxBody        = 64 << 10
	maxRedirects   = 3
	udpMaxSends    = 3
	udpFirstWait   = 2 * time.Second
)

// Prober probes one tracker URL. It is safe for concurrent use.
type Prober struct {
	policy    *netpolicy.Policy
	timeout   time.Duration
	userAgent string
	udpWait   time.Duration // the first UDP retransmission wait; it doubles
	dialer    *net.Dialer
	client    *http.Client
	// lookup resolves a UDP tracker's host name (net.DefaultResolver).
	lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// NewProber returns a Prober with the built-in egress policy (no opt-out) and
// the default timeout.
func NewProber() *Prober { return newProber(netpolicy.Default(), DefaultTimeout) }

func newProber(policy *netpolicy.Policy, timeout time.Duration) *Prober {
	p := &Prober{policy: policy, timeout: timeout, userAgent: "magnetico-web/" + buildinfo.Info().Version, udpWait: udpFirstWait,
		lookup: net.DefaultResolver.LookupNetIP}
	p.dialer = &net.Dialer{ControlContext: policy.ControlContext}
	p.client = &http.Client{
		Transport: &http.Transport{
			Proxy:               nil, // a proxy from the environment would be dialled instead of the tracker
			DialContext:         p.dialer.DialContext,
			TLSHandshakeTimeout: timeout,
			DisableKeepAlives:   true,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errTooManyRedirects
			}
			// The redirect target gets no announce parameters either, and no
			// Referer: the previous URL may carry a passkey. It is dialled
			// through the policy again.
			withoutAnnounceParams(req.URL)
			req.Header.Del("Referer")
			return nil
		},
	}
	return p
}

var errTooManyRedirects = errors.New("too many redirects")

// Probe makes one probe of rawURL, bounded by the probe timeout.
func (p *Prober) Probe(ctx context.Context, rawURL string) Result {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return Result{Outcome: Invalid, Detail: "the URL cannot be parsed"}
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	switch strings.ToLower(u.Scheme) {
	case "udp":
		if !validPort(u.Port()) {
			return Result{Outcome: Invalid, Detail: "the URL's port is out of range"}
		}
		if !isASCII(u.Hostname()) {
			// Go's resolver does not convert an IDN host name to punycode, so
			// the lookup would always fail and be retried as transient.
			return Result{Outcome: Invalid, Detail: "non-ASCII host name; store it as punycode (xn--...)"}
		}
		return p.probeUDP(ctx, u)
	case "http", "https":
		if !validPort(u.Port()) {
			return Result{Outcome: Invalid, Detail: "the URL's port is out of range"}
		}
		return p.probeHTTP(ctx, u)
	case "ws", "wss":
		return Result{Outcome: Unsupported, Detail: "WebSocket trackers are not checked"}
	}
	return Result{Outcome: Invalid, Detail: "unknown URL scheme"}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// validPort reports whether a URL's port is absent or 1-65535 (url.Parse
// accepts any digits, and such a URL can be stored).
func validPort(port string) bool {
	if port == "" {
		return true
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0
}

// BEP 15 connect request.
const (
	udpProtocolID = 0x41727101980
	actionConnect = 0
	actionError   = 3
)

// probeUDP probes the first allowed IPv6 and the first allowed IPv4 address of
// the tracker, in the resolver's order, one after the other within the probe
// timeout. A UDP "dial" sends nothing, so the dialer cannot notice a dead
// address and fall back to the other family by itself; probing both keeps a
// broken path of one family from marking a tracker dead that clients reach
// over the other.
func (p *Prober) probeUDP(ctx context.Context, u *url.URL) Result {
	if u.Port() == "" {
		return Result{Outcome: Invalid, Detail: "a UDP tracker URL needs a port"}
	}
	port, _ := strconv.ParseUint(u.Port(), 10, 16) // checked by validPort
	addrs, err := p.lookup(ctx, "ip", u.Hostname())
	if err != nil {
		return classify(err)
	}
	if len(addrs) == 0 {
		return Result{Outcome: DNSError, Detail: "the host name has no address"}
	}
	targets := udpTargets(addrs, p.policy)
	if len(targets) == 0 {
		return refusedResult
	}
	end, _ := ctx.Deadline()
	var res Result
	for i, a := range targets {
		// Each address gets an equal share of the time that is left.
		actx, cancel := context.WithDeadline(ctx, time.Now().Add(time.Until(end)/time.Duration(len(targets)-i)))
		r := p.probeUDPAddr(actx, netip.AddrPortFrom(a, uint16(port)))
		cancel()
		if r.Outcome == OK || ctx.Err() != nil {
			return r
		}
		// Keep the first failure; "refused" only when every address is refused.
		if i == 0 || res.Outcome == Refused {
			res = r
		}
	}
	return res
}

// udpTargets picks the first IPv6 and the first IPv4 address that the policy
// allows, in order; an address it refuses is skipped, as the HTTP dialer
// skips it, so that a public address behind a private one is still probed.
// The dial goes through the policy's ControlContext as well.
func udpTargets(addrs []netip.Addr, policy *netpolicy.Policy) []netip.Addr {
	var out []netip.Addr
	var v4, v6 bool
	for _, a := range addrs {
		if !policy.Allowed(a) {
			continue
		}
		switch a = a.Unmap(); {
		case a.Is4() && !v4:
			v4 = true
			out = append(out, a)
		case a.Is6() && !v6:
			v6 = true
			out = append(out, a)
		}
	}
	return out
}

func (p *Prober) probeUDPAddr(ctx context.Context, addr netip.AddrPort) Result {
	conn, err := p.dialer.DialContext(ctx, "udp", addr.String())
	if err != nil {
		return classify(err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	var req [16]byte
	binary.BigEndian.PutUint64(req[0:8], udpProtocolID)
	binary.BigEndian.PutUint32(req[8:12], actionConnect)
	// Every transmission has its own transaction id, so that a late answer to
	// an earlier one is timed from the request it answers.
	var sent [udpMaxSends]udpSend
	end, _ := ctx.Deadline()
	buf := make([]byte, 2048)
	unexpected := false
	wait := p.udpWait
	for send := 0; send < udpMaxSends && time.Now().Before(end); send++ {
		if _, err := rand.Read(req[12:16]); err != nil {
			return Result{Outcome: Error, Detail: "no randomness for the transaction id"}
		}
		copy(sent[send].txID[:], req[12:16])
		sent[send].at = time.Now()
		if _, err := conn.Write(req[:]); err != nil {
			return classify(err)
		}
		deadline := sent[send].at.Add(wait)
		if send == udpMaxSends-1 || deadline.After(end) {
			deadline = end
		}
		_ = conn.SetReadDeadline(deadline)
		if ctx.Err() != nil {
			// Cancelled before the new deadline was set: the deadline set on
			// cancellation was just replaced, so do not wait for the new one.
			return timeoutResult(unexpected)
		}
		wait *= 2
		for {
			n, err := conn.Read(buf)
			if err != nil {
				if isTimeout(err) && ctx.Err() == nil && time.Now().Before(end) {
					break // resend
				}
				if isTimeout(err) {
					return timeoutResult(unexpected)
				}
				return classify(err)
			}
			at, ok := answered(buf[:n], sent[:send+1])
			if !ok {
				unexpected = true
				continue
			}
			switch action := binary.BigEndian.Uint32(buf[0:4]); {
			case action == actionConnect && n >= 16:
				return Result{Outcome: OK, Latency: time.Since(at)}
			case action == actionError:
				// The message itself is not kept: it is the remote side's text.
				return Result{Outcome: OK, Latency: time.Since(at), Detail: "the tracker answered with a BEP 15 error response"}
			}
			unexpected = true
		}
	}
	return timeoutResult(unexpected)
}

// udpSend is one transmission of the connect request.
type udpSend struct {
	txID [4]byte
	at   time.Time
}

// answered returns the time of the transmission a datagram answers (by its
// transaction id); false for a datagram too short to carry one or for an
// unknown id.
func answered(reply []byte, sent []udpSend) (time.Time, bool) {
	if len(reply) < 8 {
		return time.Time{}, false
	}
	for _, s := range sent {
		if bytes.Equal(reply[4:8], s.txID[:]) {
			return s.at, true
		}
	}
	return time.Time{}, false
}

func timeoutResult(unexpected bool) Result {
	if unexpected {
		return Result{Outcome: NotTracker, Detail: "replies that are not BEP 15 connect responses"}
	}
	return Result{Outcome: Timeout, Detail: "no reply"}
}

func (p *Prober) probeHTTP(ctx context.Context, u *url.URL) Result {
	target := *u
	withoutAnnounceParams(&target)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return Result{Outcome: Invalid, Detail: "the URL cannot be requested"}
	}
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "*/*")
	sent := time.Now()
	resp, err := p.client.Do(req)
	if err != nil {
		return classify(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	latency := time.Since(sent)
	if err != nil {
		return classify(err)
	}
	if len(body) > maxBody {
		return Result{Outcome: NotTracker, Latency: latency, Detail: fmt.Sprintf("HTTP %d with a reply larger than 64 KiB", resp.StatusCode)}
	}
	hasReason, ok := trackerReply(body)
	if !ok {
		what := "without a bencoded reply"
		if bencodedNonDictionary(body) {
			what = "with a bencoded reply that is not a dictionary"
		}
		return Result{Outcome: NotTracker, Latency: latency, Detail: fmt.Sprintf("HTTP %d %s", resp.StatusCode, what)}
	}
	// The failure reason itself is not kept: it is the remote side's text,
	// and some trackers echo the request (a passkey) in it.
	what := "a bencoded dictionary"
	if hasReason {
		what = "a bencoded failure reason"
	}
	return Result{Outcome: OK, Latency: latency, Detail: fmt.Sprintf("HTTP %d with %s", resp.StatusCode, what)}
}

// announceParams are the announce request's parameters (BEP 3, BEP 7, BEP 23
// and common extensions). The probe never sends them: with an info hash, a
// peer id and a port the request would be a real announce.
var announceParams = map[string]bool{
	"info_hash": true, "peer_id": true, "port": true, "uploaded": true, "downloaded": true, "left": true,
	"corrupt": true, "redundant": true, "event": true, "ip": true, "ipv4": true, "ipv6": true, "numwant": true,
	"key": true, "trackerid": true, "compact": true, "no_peer_id": true, "supportcrypto": true,
	"requirecrypto": true, "cryptoport": true, "localip": true,
}

// withoutAnnounceParams removes the announce parameters from u's query (by
// name, ignoring case), keeping every other component as it is written (a
// private tracker's passkey, for example). When no query is left it asks for
// an empty one ("announce?"): opentracker takes a request without '?' for a
// bad request and answers it with an HTML page instead of its bencoded
// failure reason.
func withoutAnnounceParams(u *url.URL) {
	var kept []string
	for _, part := range strings.Split(u.RawQuery, "&") {
		if part == "" {
			continue
		}
		name, _, _ := strings.Cut(part, "=")
		if n, err := url.QueryUnescape(name); err == nil {
			name = n
		}
		if !announceParams[strings.ToLower(name)] {
			kept = append(kept, part)
		}
	}
	u.RawQuery = strings.Join(kept, "&")
	u.ForceQuery = u.RawQuery == ""
}

// maxReplyNesting bounds the nesting of a reply before it is decoded (the
// decoder recurses once per level); a tracker's reply nests three levels.
const maxReplyNesting = 16

// trackerReply reports whether body is one bencoded dictionary followed by
// nothing but white space, and whether it has a "failure reason" string. The
// order of the keys is not checked: clients accept a reply whose keys are
// not sorted, so a tracker that sends one answers.
func trackerReply(body []byte) (hasReason, ok bool) {
	if len(body) == 0 || body[0] != 'd' || bencode.CheckDepth(body, maxReplyNesting) != nil {
		return false, false
	}
	dec := bencode.NewDecoder(bytes.NewReader(body))
	dec.MaxStrLen = maxBody // a declared string length is allocated before it is read
	var dict map[string]bencode.Bytes
	if err := dec.Decode(&dict); err != nil || len(bytes.TrimSpace(body[dec.Offset:])) != 0 {
		return false, false
	}
	if raw, found := dict["failure reason"]; found {
		var v any
		if bencode.Unmarshal(raw, &v) == nil {
			_, hasReason = v.(string)
		}
	}
	return hasReason, true
}

// bencodedNonDictionary reports whether body is a bencoded value other than a
// dictionary (for the detail of a not_tracker result).
func bencodedNonDictionary(body []byte) bool {
	if len(body) == 0 || body[0] == 'd' || bencode.CheckDepth(body, maxReplyNesting) != nil {
		return false
	}
	var v any
	return bencode.Unmarshal(bytes.TrimSpace(body), &v) == nil
}

func isTimeout(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// classify maps a network error to an outcome and a fixed explanation (the
// error text itself is never stored: it may carry the URL).
func classify(err error) Result {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var recordErr tls.RecordHeaderError
	var alertErr tls.AlertError
	switch {
	case errors.Is(err, netpolicy.ErrRefused):
		return refusedResult
	case errors.As(err, &dnsErr):
		switch {
		case dnsErr.IsNotFound:
			return Result{Outcome: DNSError, Detail: "the host name does not exist"}
		case dnsErr.IsTimeout:
			return Result{Outcome: DNSError, Detail: "the DNS lookup timed out"}
		}
		return Result{Outcome: DNSError, Detail: "the DNS lookup failed"}
	case errors.Is(err, errTooManyRedirects):
		return Result{Outcome: NotTracker, Detail: "too many redirects"}
	case errors.Is(err, context.Canceled):
		return Result{Outcome: Error, Detail: "cancelled"}
	case isTimeout(err):
		return Result{Outcome: Timeout, Detail: "no reply"}
	case errors.Is(err, syscall.ECONNREFUSED):
		return Result{Outcome: ConnectError, Detail: "connection refused"}
	case errors.Is(err, syscall.ECONNRESET):
		return Result{Outcome: ConnectError, Detail: "connection reset"}
	case errors.Is(err, syscall.EHOSTUNREACH):
		return Result{Outcome: ConnectError, Detail: "host unreachable"}
	case errors.Is(err, syscall.ENETUNREACH):
		return Result{Outcome: ConnectError, Detail: "network unreachable"}
	case errors.As(err, &certErr), errors.As(err, &unknownAuth), errors.As(err, &hostErr):
		return Result{Outcome: ConnectError, Detail: "the TLS certificate was not accepted"}
	case errors.As(err, &recordErr), errors.As(err, &alertErr), isHTTPOnHTTPS(err):
		return Result{Outcome: ConnectError, Detail: "TLS handshake failed (not an HTTPS server?)"}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return Result{Outcome: ConnectError, Detail: "the connection was closed early"}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return Result{Outcome: ConnectError, Detail: "the connection failed"}
	}
	return Result{Outcome: Error, Detail: "unexpected error"}
}

// isHTTPOnHTTPS reports net/http's untyped error for an https:// URL that
// reached a plain-HTTP port. The text is only matched, never stored.
func isHTTPOnHTTPS(err error) bool {
	return strings.Contains(err.Error(), "server gave HTTP response to HTTPS client")
}

func clipDetail(s string) string {
	r := []rune(s)
	if len(r) <= MaxDetail {
		return s
	}
	return string(r[:MaxDetail-1]) + "…"
}
