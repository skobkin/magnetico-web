package admin

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/server"
)

const crawlerUUID = "11111111-2222-4333-8444-555555555555"

func withPrincipal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(access.IntoContext(r.Context(), access.Grant(1, "root"))))
	})
}

func TestTelemetryRoutesRefuseWithoutAPrincipal(t *testing.T) {
	srv := newServer(t)
	srv.Router().SetGuard(server.Admin, passThrough)
	srv.Router().SetGuard(server.AdminJSON, passThrough)
	Install(srv, stats.NewService(nil), data.New(nil), TrackerCheck{})
	for _, p := range []string{"/admin/crawlers/" + crawlerUUID, "/admin/api/crawlers/" + crawlerUUID + "/series?group=dht&range=day"} {
		req := httptest.NewRequest("GET", "https://magnet.example.org"+p, nil)
		req.RemoteAddr = "203.0.113.9:1"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s without a Principal: %d, want 403", p, rec.Code)
		}
	}
}

// Malformed ids and parameters are refused before anything is read (the
// service has no database here: reaching it would fail differently).
func TestTelemetryRoutesParseStrictly(t *testing.T) {
	srv := newServer(t)
	srv.Router().SetGuard(server.Admin, withPrincipal)
	srv.Router().SetGuard(server.AdminJSON, withPrincipal)
	Install(srv, stats.NewService(nil), data.New(nil), TrackerCheck{})
	for _, p := range []string{
		"/admin/crawlers/not-a-uuid",
		"/admin/crawlers/11111111-2222-4333-8444-55555555555A",
		"/admin/api/crawlers/not-a-uuid/series?group=dht&range=day",
		"/admin/api/crawlers/" + crawlerUUID + "/series?range=day",
		"/admin/api/crawlers/" + crawlerUUID + "/series?group=dht",
		"/admin/api/crawlers/" + crawlerUUID + "/series?group=dht&range=day&range=week",
		"/admin/api/crawlers/" + crawlerUUID + "/series?group=dht&range=day&extra=1",
		"/admin/api/crawlers/" + crawlerUUID + "/series?group=" + strings.Repeat("x", 40) + "&range=day",
	} {
		req := httptest.NewRequest("GET", "https://magnet.example.org"+p, nil)
		req.RemoteAddr = "203.0.113.9:1"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", p, rec.Code)
		}
	}
}

var addressLike = regexp.MustCompile(`\b\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}\b|https?://|/var/|/home/|\[[0-9a-f]*:[0-9a-f:]+\]`)

func detail() stats.CrawlerDetail {
	last := int64(1 << 30)
	l := &stats.TelemetryLatest{LastReportAt: time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC), Age: 40 * time.Second, IntervalS: 60,
		SessionStartedAt: time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC), UptimeMs: 3_600_000, ClockSkewMs: -7000,
		Build: stats.TelemetryBuild{Version: "0.8.0", Commit: "63b2585c", Go: "go1.27.4", OS: "linux", Arch: "amd64"}}
	for i, c := range telemetry.Config {
		l.Config[i] = c.Min
	}
	l.GaugeLast[telemetry.GaugeIndex("queue_bytes")] = &last
	return stats.CrawlerDetail{
		Ingest:         stats.IngestStatus{State: stats.IngestOK},
		StatsAvailable: true,
		Crawler: &stats.CrawlerRow{ID: crawlerUUID, Name: "alpha", Enabled: true, CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
			Activity: &stats.Activity{FirstSeen: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), LastSeen: time.Now(), LastIP: "203.0.113.7", Received: 5}},
		Telemetry: stats.CrawlerTelemetry{State: stats.TelemetryReporting, Latest: l, MultiSession24h: true,
			Receipt: &stats.TelemetryReceipt{Counts: map[string]int64{"reports_stored": 12}},
			Rates:   []stats.CurrentRate{{Key: "dht_results", Value: 12.5}}, RatesAt: time.Date(2026, 11, 29, 9, 59, 0, 0, time.UTC)},
	}
}

func renderCrawler(t *testing.T, d stats.CrawlerDetail) string {
	t.Helper()
	srv := newServer(t)
	pg := buildCrawlerDetail(chrome{Tabs: tabs("crawlers"), Tab: "crawlers", IsAdmin: true}, d, stats.Freshness{FetchedAt: time.Now()}, time.Now())
	rec := httptest.NewRecorder()
	if err := srv.Renderer().Render(rec, 200, "admin_crawler", pg); err != nil {
		t.Fatal(err)
	}
	return rec.Body.String()
}

// Privacy is scoped to telemetry data: the telemetry sections carry no
// address, URL or path, while the registry and activity header keeps the
// authorised last address (spec §6.5).
func TestCrawlerPagePrivacyAndContent(t *testing.T) {
	page := renderCrawler(t, detail())
	i := strings.Index(page, `id="telemetry"`)
	if i < 0 {
		t.Fatal("no telemetry section")
	}
	head, tele := page[:i], page[i:]
	if j := strings.Index(tele, "Read at "); j > 0 {
		tele = tele[:j] // the telemetry sections end before the page footer
	}
	if !strings.Contains(head, "203.0.113.7") {
		t.Fatal("the existing last address is not shown in the registry header")
	}
	tele = regexp.MustCompile(`<script[^>]*>`).ReplaceAllString(tele, "")
	if m := addressLike.FindString(tele); m != "" {
		t.Fatalf("the telemetry sections contain %q", m)
	}
	for _, want := range []string{"reporting", "0.8.0", "63b2585c", "linux/amd64", "12.5/s", "1.0 GiB", "behind the database clock",
		"several sessions", "data-query=\"telemetry\"", "/admin/api/crawlers/" + crawlerUUID + "/series"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	// Unavailable telemetry: the state and the reason, no charts.
	d := detail()
	d.Telemetry = stats.CrawlerTelemetry{State: stats.TelemetryUnavailable, Problem: "The web database role lacks privileges on the crawler telemetry tables"}
	page = renderCrawler(t, d)
	if !strings.Contains(page, "lacks privileges on the crawler telemetry tables") || strings.Contains(page, "data-chart=") {
		t.Fatal("unavailable telemetry")
	}
}

// The telemetry JSON carries numbers, notes and labels only.
func TestTelemetrySeriesJSONPrivacy(t *testing.T) {
	v := 2.5
	c := int64(150)
	s := stats.TelemetrySeries{Query: stats.TelemetryQuery{CrawlerID: crawlerUUID, Group: "dht", Range: "hour"}, Resolution: "minute",
		Buckets: []time.Time{time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)}, Open: []bool{true}, Notes: [][]string{{"open"}},
		Lines: []stats.TelemetryLine{{Key: "dht_results", Label: "results", Unit: "per_s", Group: "results per second", Values: []*float64{&v}, Counts: []*int64{&c}}}}
	out := telemetrySeriesJSON{Chart: "dht", Granularity: "hour", Resolution: s.Resolution, Period: "latest", Partial: s.Open, Notes: s.Notes}
	for _, l := range s.Lines {
		out.Lines = append(out.Lines, telemetryLineJSON{l.Key, l.Label, l.Unit, l.Group, l.Stack, l.Values, l.Counts, l.Min, l.Max})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if m := addressLike.FindString(string(raw)); m != "" {
		t.Fatalf("the telemetry JSON contains %q: %s", m, raw)
	}
}

func TestCrawlerListShowsTelemetryAndVersion(t *testing.T) {
	page := stats.CrawlerPage{Ingest: stats.IngestStatus{State: stats.IngestOK}, StatsAvailable: true, TelemetryAvailable: true,
		Items: []stats.CrawlerRow{
			{ID: crawlerUUID, Name: "alpha", Enabled: true, Telemetry: &stats.TelemetrySummary{State: stats.TelemetryStale, Age: 5 * time.Minute, IntervalS: 60, Version: "0.8.0"}},
			{ID: "11111111-2222-4333-8444-000000000000", Name: "beta", Enabled: true},
		}}
	pg := buildCrawlersPage(chrome{}, page, stats.Freshness{FetchedAt: time.Now()}, time.Now())
	if pg.Items[0].Telemetry != "stale · 5 min ago" || pg.Items[0].Version != "0.8.0" || pg.Items[1].Telemetry != "no telemetry" || pg.Items[1].Version != dash {
		t.Fatalf("%+v %+v", pg.Items[0], pg.Items[1])
	}
	page.TelemetryAvailable = false
	if pg = buildCrawlersPage(chrome{}, page, stats.Freshness{FetchedAt: time.Now()}, time.Now()); pg.Items[0].Telemetry != "unavailable" {
		t.Fatalf("%+v", pg.Items[0])
	}
}

// Every accepted value renders without overflow (review of #72): a gauge in
// seconds may reach 2^44, which no time.Duration holds.
func TestCrawlerPageNumericBoundaries(t *testing.T) {
	for _, tc := range []struct {
		s    int64
		want string
	}{
		{-1, "0 s"}, {0, "0 s"}, {119, "119 s"}, {120, "2 min"}, {3599, "59 min"}, {3600, "1 h 0 min"},
		{48*3600 - 1, "47 h 59 min"}, {48 * 3600, "2 days"}, {telemetry.GaugeMax, "203613264 days"}, {math.MaxInt64, "106751991167300 days"},
	} {
		if got := fmtSeconds(tc.s); got != tc.want {
			t.Errorf("fmtSeconds(%d) = %q, want %q", tc.s, got, tc.want)
		}
	}
	if got := fmtMs(telemetry.MaxUptimeMs); got != "3652 days" {
		t.Errorf("fmtMs(MaxUptimeMs) = %q", got)
	}
	d := detail()
	l := d.Telemetry.Latest
	top, zero := telemetry.GaugeMax, int64(0)
	for i := range l.GaugeLast {
		l.GaugeLast[i] = &top
	}
	l.GaugeLast[telemetry.GaugeIndex("leech_active")] = &zero
	for i, c := range telemetry.Config {
		l.Config[i] = c.Max
	}
	l.UptimeMs, l.ClockSkewMs, l.Age = telemetry.MaxUptimeMs, -telemetry.ClockSkewMax, time.Duration(math.MaxInt64)
	page := renderCrawler(t, d)
	for _, want := range []string{"203613264 days", "3652 days", "30092 days behind the database clock"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if regexp.MustCompile(`>\s*-\d`).MatchString(page) {
		t.Error("the page renders a negative number")
	}
	l.ClockSkewMs = telemetry.ClockSkewMax
	if page := renderCrawler(t, d); !strings.Contains(page, "30092 days ahead of the database clock") {
		t.Error("the largest positive skew")
	}
}
