// Package trackercheck checks whether the trackers of the public tracker list
// answer (issue #74, web-v1 §8.3.6): one protocol handshake per tracker, never
// an announce for a real torrent. UDP trackers get the BEP 15 connect request;
// HTTP(S) trackers get a GET of the announce URL without parameters, to which a
// tracker answers with a bencoded dictionary (normally a "failure reason").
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
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
	"unicode"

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

// Outcomes lists every outcome, in the order of the schema's CHECK.
var Outcomes = []Outcome{OK, NotTracker, Timeout, DNSError, ConnectError, Refused, Invalid, Unsupported, Error}

// Transient reports whether another attempt may give a different outcome.
// Deterministic outcomes (refused, invalid, unsupported) and OK are final.
func (o Outcome) Transient() bool {
	switch o {
	case NotTracker, Timeout, DNSError, ConnectError, Error:
		return true
	}
	return false
}

// Failure reports whether the outcome counts as a failed check: everything
// but OK and Unsupported.
func (o Outcome) Failure() bool { return o != OK && o != Unsupported }

// Result is the outcome of one probe (or, from Runner.Check, of the last
// attempt of a run).
type Result struct {
	Outcome Outcome
	// Latency is the time from the request that was answered to its answer;
	// zero when nothing answered.
	Latency time.Duration
	// Detail is a short, classified explanation (at most MaxDetail runes). It
	// never contains the tracker URL: a private tracker's passkey may sit in
	// its path.
	Detail string
	// Attempts is the number of probes the run made (Runner.Check only).
	Attempts int
}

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
}

// NewProber returns a Prober with the built-in egress policy (no opt-out) and
// the default timeout.
func NewProber() *Prober { return newProber(netpolicy.Default(), DefaultTimeout) }

func newProber(policy *netpolicy.Policy, timeout time.Duration) *Prober {
	p := &Prober{policy: policy, timeout: timeout, userAgent: "magnetico-web/" + buildinfo.Info().Version, udpWait: udpFirstWait}
	p.dialer = &net.Dialer{ControlContext: policy.ControlContext}
	p.client = &http.Client{
		Transport: &http.Transport{
			Proxy:               nil, // a proxy from the environment would be dialled instead of the tracker
			DialContext:         p.dialer.DialContext,
			TLSHandshakeTimeout: timeout,
			DisableKeepAlives:   true,
			ForceAttemptHTTP2:   true,
		},
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errTooManyRedirects
			}
			return nil // every redirect target is dialled through the policy again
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
		return p.probeUDP(ctx, u)
	case "http", "https":
		return p.probeHTTP(ctx, rawURL)
	case "ws", "wss":
		return Result{Outcome: Unsupported, Detail: "WebSocket trackers are not checked"}
	}
	return Result{Outcome: Invalid, Detail: "unknown URL scheme"}
}

// BEP 15 connect request.
const (
	udpProtocolID = 0x41727101980
	actionConnect = 0
	actionError   = 3
)

func (p *Prober) probeUDP(ctx context.Context, u *url.URL) Result {
	if u.Port() == "" {
		return Result{Outcome: Invalid, Detail: "a UDP tracker URL needs a port"}
	}
	conn, err := p.dialer.DialContext(ctx, "udp", net.JoinHostPort(u.Hostname(), u.Port()))
	if err != nil {
		return classify(err)
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	var req [16]byte
	binary.BigEndian.PutUint64(req[0:8], udpProtocolID)
	binary.BigEndian.PutUint32(req[8:12], actionConnect)
	if _, err := rand.Read(req[12:16]); err != nil {
		return Result{Outcome: Error, Detail: "no randomness for the transaction id"}
	}
	txID := req[12:16]
	end, _ := ctx.Deadline()
	buf := make([]byte, 2048)
	unexpected := false
	wait := p.udpWait
	for send := 0; send < udpMaxSends && time.Now().Before(end); send++ {
		sent := time.Now()
		if _, err := conn.Write(req[:]); err != nil {
			return classify(err)
		}
		deadline := sent.Add(wait)
		if send == udpMaxSends-1 || deadline.After(end) {
			deadline = end
		}
		_ = conn.SetReadDeadline(deadline)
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
			if n < 8 || !bytes.Equal(buf[4:8], txID) {
				unexpected = true
				continue
			}
			switch action := binary.BigEndian.Uint32(buf[0:4]); {
			case action == actionConnect && n >= 16:
				return Result{Outcome: OK, Latency: time.Since(sent)}
			case action == actionError:
				return Result{Outcome: OK, Latency: time.Since(sent), Detail: clipDetail("the tracker answered with an error: " + printable(buf[8:n]))}
			}
			unexpected = true
		}
	}
	return timeoutResult(unexpected)
}

func timeoutResult(unexpected bool) Result {
	if unexpected {
		return Result{Outcome: NotTracker, Detail: "replies that are not BEP 15 connect responses"}
	}
	return Result{Outcome: Timeout, Detail: "no reply"}
}

func (p *Prober) probeHTTP(ctx context.Context, rawURL string) Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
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
	var v any
	err = bencode.Unmarshal(body, &v)
	var trailing bencode.ErrUnusedTrailingBytes
	if err != nil && !errors.As(err, &trailing) {
		return Result{Outcome: NotTracker, Latency: latency, Detail: fmt.Sprintf("HTTP %d without a bencoded reply", resp.StatusCode)}
	}
	dict, ok := v.(map[string]any)
	if !ok {
		return Result{Outcome: NotTracker, Latency: latency, Detail: fmt.Sprintf("HTTP %d with a bencoded reply that is not a dictionary", resp.StatusCode)}
	}
	detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if reason, ok := dict["failure reason"].(string); ok {
		detail += ", failure reason: " + printable([]byte(reason))
	}
	return Result{Outcome: OK, Latency: latency, Detail: clipDetail(detail)}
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
	switch {
	case errors.Is(err, netpolicy.ErrRefused):
		return Result{Outcome: Refused, Detail: "the address is refused by the egress policy (not globally reachable)"}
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
		return Result{Outcome: ConnectError, Detail: "the TLS certificate is not valid"}
	case errors.As(err, &recordErr):
		return Result{Outcome: ConnectError, Detail: "the TLS handshake failed"}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return Result{Outcome: ConnectError, Detail: "the connection was closed early"}
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return Result{Outcome: ConnectError, Detail: "the connection failed"}
	}
	return Result{Outcome: Error, Detail: "unexpected error"}
}

// printable keeps the printable runes of a remote message, collapsing
// whitespace, so that a tracker cannot inject control characters.
func printable(b []byte) string {
	var sb strings.Builder
	for _, r := range strings.ToValidUTF8(string(b), "?") {
		switch {
		case unicode.IsSpace(r):
			r = ' '
		case !unicode.IsPrint(r):
			r = '?'
		}
		sb.WriteRune(r)
		if sb.Len() > 4*MaxDetail {
			break
		}
	}
	return strings.Join(strings.Fields(sb.String()), " ")
}

func clipDetail(s string) string {
	r := []rune(s)
	if len(r) <= MaxDetail {
		return s
	}
	return string(r[:MaxDetail-1]) + "…"
}
