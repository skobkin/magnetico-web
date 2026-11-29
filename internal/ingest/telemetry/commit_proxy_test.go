// A copy of the #73 commit proxy (internal/schemamig/commit_proxy_test.go):
// it cuts the connection around the first COMMIT after an armed message.

package telemetry

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// cutMode says where the proxy cuts the connection around the armed COMMIT.
type cutMode int

const (
	// cutAfterCommit forwards COMMIT, lets the server commit (its reply is
	// read and discarded) and closes the client side: the client cannot
	// know the outcome.
	cutAfterCommit cutMode = iota
	// cutBeforeCommit never forwards COMMIT: the server rolls back.
	cutBeforeCommit
	// cutAtMarker closes both sides at the first frontend message containing
	// the marker, which the server never receives.
	cutAtMarker
)

// commitProxy forwards PostgreSQL traffic and cuts the connection at the first
// COMMIT after a frontend message containing the arming marker.
type commitProxy struct {
	ln       net.Listener
	upstream string
	mode     cutMode
	marker   []byte

	wg    sync.WaitGroup
	mu    sync.Mutex
	conns []net.Conn
	cut   chan struct{}
	once  sync.Once
}

func startCommitProxy(t *testing.T, dsn string, mode cutMode, marker string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host == "" || strings.HasPrefix(u.Host, "/") || u.Query().Get("host") != "" {
		t.Skip("the commit proxy needs a TCP DSN") // never in CI: the harness DSN there is TCP
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &commitProxy{ln: ln, upstream: u.Host, mode: mode, marker: []byte(marker), cut: make(chan struct{})}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			p.wg.Add(1)
			go func() {
				defer p.wg.Done()
				p.handle(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
	u.Host = ln.Addr().String()
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}

func (p *commitProxy) track(c net.Conn) {
	p.mu.Lock()
	p.conns = append(p.conns, c)
	p.mu.Unlock()
}

func readMsg(r io.Reader, typed bool) ([]byte, error) {
	hdr := 4
	if typed {
		hdr = 5
	}
	buf := make([]byte, hdr)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint32(buf[hdr-4:]))
	if n < 4 {
		return nil, errors.New("bad length")
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	return append(buf, body...), nil
}

func (p *commitProxy) handle(client net.Conn) {
	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		_ = client.Close()
		return
	}
	p.track(client)
	p.track(server)
	defer client.Close()
	defer server.Close()

	var swallowMu sync.Mutex
	swallow := false
	p.wg.Add(1)
	go func() { // server → client, message by message after the startup
		defer p.wg.Done()
		for {
			msg, err := readMsg(server, true)
			if err != nil {
				_ = client.Close()
				return
			}
			swallowMu.Lock()
			drop := swallow
			swallowMu.Unlock()
			if drop {
				if msg[0] == 'Z' { // ReadyForQuery after the COMMIT: the server committed
					_ = client.Close()
					return
				}
				continue
			}
			if _, err := client.Write(msg); err != nil {
				return
			}
		}
	}()

	// The startup message has no type byte.
	start, err := readMsg(client, false)
	if err != nil {
		return
	}
	if _, err := server.Write(start); err != nil {
		return
	}
	armed := false
	for {
		msg, err := readMsg(client, true)
		if err != nil {
			return
		}
		if bytes.Contains(msg, p.marker) {
			armed = true
			if p.mode == cutAtMarker {
				p.once.Do(func() { close(p.cut) })
				_ = server.Close()
				_ = client.Close()
				return
			}
		}
		if armed && msg[0] == 'Q' && strings.EqualFold(strings.TrimRight(string(msg[5:]), "\x00"), "commit") {
			p.once.Do(func() { close(p.cut) })
			if p.mode == cutBeforeCommit {
				_ = server.Close()
				_ = client.Close()
				return
			}
			swallowMu.Lock()
			swallow = true
			swallowMu.Unlock()
			_, _ = server.Write(msg)
			// The server → client goroutine closes the client after the reply.
			continue
		}
		if _, err := server.Write(msg); err != nil {
			return
		}
	}
}
