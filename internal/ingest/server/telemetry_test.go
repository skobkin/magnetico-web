package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/ingest/crawlerauth"
	"github.com/skobkin/magnetico-web/internal/ingest/stats"
	ingesttelemetry "github.com/skobkin/magnetico-web/internal/ingest/telemetry"
	"github.com/skobkin/magnetico-web/internal/telemetry"
)

type fakeTelemetry struct {
	mu      sync.Mutex
	calls   []string
	result  ingesttelemetry.Result
	err     error
	reports []*telemetry.Report
}

func (f *fakeTelemetry) Submit(_ context.Context, crawlerID string, r *telemetry.Report) (ingesttelemetry.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, crawlerID)
	f.reports = append(f.reports, r)
	if f.err != nil {
		return "", f.err
	}
	if f.result == "" {
		return ingesttelemetry.Stored, nil
	}
	return f.result, nil
}

func (f *fakeTelemetry) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

type fakeLimiter struct {
	allow bool
	wait  int
}

func (f fakeLimiter) Allow(string) (bool, int) { return f.allow, f.wait }

func telemetryBody(t *testing.T, mutate func(*telemetry.Report)) []byte {
	t.Helper()
	r := &telemetry.Report{
		V: 1, SessionID: telemetry.NewSessionID(), Seq: 1, UptimeMs: 60_000, IntervalMs: 60_000, SentAt: 1_764_400_000_000,
		Build: telemetry.Build{Version: "0.8.0", Commit: "unknown", Go: "go1.27.4", OS: "linux", Arch: "amd64"},
	}
	for i, k := range telemetry.Config {
		r.Config[i] = k.Min
	}
	for i, g := range telemetry.Gauges {
		if g.Sampling == telemetry.AtReport && !g.Optional {
			r.Gauges[i] = telemetry.Gauge{Present: true, Last: 1, Min: 1, Max: 1, Sum: 1, N: 1}
		}
	}
	if mutate != nil {
		mutate(r)
	}
	b, err := r.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func telemetryEnv(t *testing.T, mutate func(*Config, *fakeTelemetry)) (*env, *fakeTelemetry) {
	f := &fakeTelemetry{}
	e := newEnv(t, func(c *Config) {
		c.Telemetry = f
		if mutate != nil {
			mutate(c, f)
		}
	})
	return e, f
}

func TestTelemetryStored(t *testing.T) {
	e, f := telemetryEnv(t, nil)
	resp, body := e.post(t, "/telemetry", testToken, "application/json", telemetryBody(t, nil))
	if resp.StatusCode != http.StatusAccepted || strings.TrimSpace(string(body)) != `{"result":"stored"}` {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	if f.n() != 1 || f.calls[0] != testIdentity.CrawlerID {
		t.Fatalf("store calls %v: the identity comes from the credential", f.calls)
	}
}

func TestTelemetryCodes(t *testing.T) {
	big := append(telemetryBody(t, nil), bytes.Repeat([]byte(" "), telemetry.MaxBodyBytes)...)
	for _, tc := range []struct {
		name     string
		mutate   func(*Config, *fakeTelemetry)
		token    string
		ctype    string
		body     []byte
		status   int
		code     string
		retry    string
		reachesS bool
	}{
		{name: "unauthorized", token: "wrong", status: 401, code: "unauthorized"},
		{name: "auth busy", mutate: func(c *Config, _ *fakeTelemetry) { c.Auth = fakeAuth{err: crawlerauth.ErrUnavailable{Busy: true}} }, status: 503, code: "busy", retry: "60"},
		{name: "auth storage", mutate: func(c *Config, _ *fakeTelemetry) { c.Auth = fakeAuth{err: crawlerauth.ErrUnavailable{}} }, status: 503, code: "storage_unavailable", retry: "60"},
		{name: "rate limited in process", mutate: func(c *Config, _ *fakeTelemetry) { c.TelemetryLimiter = fakeLimiter{wait: 4} }, status: 429, code: "rate_limited", retry: "4"},
		{name: "content type", ctype: "text/plain", status: 415, code: "unsupported_media_type"},
		{name: "too large", body: big, status: 413, code: "payload_too_large"},
		{name: "invalid", body: []byte(`{"v":1}`), status: 400, code: "invalid_report"},
		{name: "invalid bound", body: telemetryBody(t, func(r *telemetry.Report) { r.Seq = 0 }), status: 400, code: "invalid_report"},
		{name: "unsupported version", body: bytes.Replace(telemetryBody(t, nil), []byte(`"v":1`), []byte(`"v":2`), 1), status: 400, code: "unsupported_version"},
		{name: "rate limited in the database", mutate: func(_ *Config, f *fakeTelemetry) { f.err = &ingesttelemetry.RateLimitedError{RetryAfter: 17} },
			status: 429, code: "rate_limited", retry: "17", reachesS: true},
		{name: "unavailable", mutate: func(_ *Config, f *fakeTelemetry) {
			f.err = &ingesttelemetry.UnavailableError{RetryAfter: ingesttelemetry.RetryConfigured, Reason: "x"}
		}, status: 503, code: "telemetry_unavailable", retry: "600", reachesS: true},
		{name: "storage", mutate: func(_ *Config, f *fakeTelemetry) { f.err = ingesttelemetry.ErrStorage }, status: 503, code: "storage_unavailable", retry: "60", reachesS: true},
		{name: "kill switch", mutate: func(c *Config, _ *fakeTelemetry) { c.Telemetry = nil }, status: 503, code: "telemetry_unavailable", retry: "600"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f := telemetryEnv(t, tc.mutate)
			token, ctype, body := testToken, "application/json", telemetryBody(t, nil)
			if tc.token != "" {
				token = tc.token
			}
			if tc.ctype != "" {
				ctype = tc.ctype
			}
			if tc.body != nil {
				body = tc.body
			}
			resp, b := e.post(t, "/telemetry", token, ctype, body)
			if resp.StatusCode != tc.status || errCode(t, b) != tc.code || resp.Header.Get("Retry-After") != tc.retry {
				t.Fatalf("%d %s Retry-After %q", resp.StatusCode, b, resp.Header.Get("Retry-After"))
			}
			if tc.status == 401 && resp.Header.Get("WWW-Authenticate") != "Bearer" {
				t.Fatal("WWW-Authenticate")
			}
			if (f.n() > 0) != tc.reachesS {
				t.Fatalf("store reached: %d", f.n())
			}
			if strings.Contains(string(b), testToken) || strings.Contains(string(b), "session_id") {
				t.Fatal("the error body leaks request content")
			}
		})
	}
}

func TestTelemetryMethodAndBodyUnreadBeforeAuthentication(t *testing.T) {
	e, _ := telemetryEnv(t, nil)
	req, _ := http.NewRequest(http.MethodGet, e.ts.URL+APIPrefix+"/telemetry", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET: %d", resp.StatusCode)
	}
	var read atomic.Bool
	r := httptest.NewRequest(http.MethodPost, APIPrefix+"/telemetry", readerFunc(func([]byte) (int, error) {
		read.Store(true)
		return 0, nil
	}))
	r.Header.Set("Authorization", "Bearer wrong")
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized || read.Load() {
		t.Fatalf("status %d, body read %v", rec.Code, read.Load())
	}
}

// blockingAuth holds every call until released, counting the calls.
type blockingAuth struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (b *blockingAuth) Authenticate(ctx context.Context, bearer string) (crawlerauth.Identity, error) {
	b.calls.Add(1)
	b.entered <- struct{}{}
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return testIdentity, nil
}

// With both telemetry slots taken, a request is answered 503 busy without
// reaching the authenticator (the slot is taken before authentication).
func TestTelemetryBusyBeforeAuthentication(t *testing.T) {
	auth := &blockingAuth{entered: make(chan struct{}, 4), release: make(chan struct{})}
	e, _ := telemetryEnv(t, func(c *Config, _ *fakeTelemetry) { c.Auth = auth })
	var wg sync.WaitGroup
	for range DefaultTelemetrySlots {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := e.post(t, "/telemetry", testToken, "application/json", telemetryBody(t, nil))
			if resp.StatusCode != http.StatusAccepted {
				t.Errorf("held request: %d", resp.StatusCode)
			}
		}()
	}
	for range DefaultTelemetrySlots {
		<-auth.entered
	}
	resp, b := e.post(t, "/telemetry", testToken, "application/json", telemetryBody(t, nil))
	if resp.StatusCode != http.StatusServiceUnavailable || errCode(t, b) != "busy" || auth.calls.Load() != DefaultTelemetrySlots {
		t.Fatalf("third request: %d %s, authenticator calls %d", resp.StatusCode, b, auth.calls.Load())
	}
	close(auth.release)
	wg.Wait()
}

// Telemetry requests change no ingest statistics counter (U12): only the
// authenticator's own counters, which the fake does not have.
func TestTelemetryLeavesTheIngestStatisticsUntouched(t *testing.T) {
	rec := stats.New(func() time.Time { return time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC) })
	e, _ := telemetryEnv(t, func(c *Config, _ *fakeTelemetry) { c.Stats = rec; c.TelemetryLimiter = ingesttelemetry.NewLimiter(nil) })
	for _, body := range [][]byte{telemetryBody(t, nil), []byte(`{"v":1}`), bytes.Repeat([]byte("x"), telemetry.MaxBodyBytes+10)} {
		e.post(t, "/telemetry", testToken, "application/json", body)
	}
	e.post(t, "/telemetry", "wrong", "application/json", telemetryBody(t, nil))
	e.post(t, "/telemetry", testToken, "text/plain", telemetryBody(t, nil))
	d := rec.Drain()
	raw, _ := json.Marshal(d)
	for _, h := range d.Hours {
		for i, v := range h.Counters {
			if v != 0 {
				t.Fatalf("counter %d = %d after telemetry requests: %s", i, v, raw)
			}
		}
	}
	if len(d.Crawlers) != 0 {
		t.Fatalf("crawler activity recorded: %s", raw)
	}
}
