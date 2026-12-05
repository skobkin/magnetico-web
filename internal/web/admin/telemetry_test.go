package admin

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/internal/web/ui"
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
	srv.Router().SetGuard(server.AdminForm, passThrough)
	Install(srv, stats.NewService(nil), data.New(nil), TrackerCheck{}, nil, Actions{Manager: manage.New(manage.Config{})})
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
	srv.Router().SetGuard(server.AdminForm, withPrincipal)
	Install(srv, stats.NewService(nil), data.New(nil), TrackerCheck{}, nil, Actions{Manager: manage.New(manage.Config{})})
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

func renderCrawler(t *testing.T, view string, d stats.CrawlerDetail) string {
	t.Helper()
	srv := newServer(t)
	pg := buildCrawlerDetail(chrome{Chrome: ui.Chrome{IsAdmin: true}, Tabs: tabs("crawlers"), Tab: "crawlers"}, view, d, stats.Freshness{FetchedAt: time.Now()}, time.Now())
	rec := httptest.NewRecorder()
	if err := srv.Renderer().Render(rec, 200, "admin_crawler", pg); err != nil {
		t.Fatal(err)
	}
	return rec.Body.String()
}

// section cuts the page from the opening of the section with the id to the page
// footer: what the view shows below its header.
func section(t *testing.T, page, id string) string {
	t.Helper()
	i := strings.Index(page, `id="`+id+`"`)
	if i < 0 {
		t.Fatalf("no section %q", id)
	}
	out := page[i:]
	if j := strings.Index(out, "Read at "); j > 0 {
		out = out[:j]
	}
	return regexp.MustCompile(`<script[^>]*>`).ReplaceAllString(out, "")
}

// Privacy is scoped to telemetry data: the telemetry sections of every view carry
// no address, URL or path, while the summary line and the registry keep the
// authorised last address (spec §6.5).
func TestCrawlerPagePrivacyAndContent(t *testing.T) {
	for view, want := range map[string][]string{
		viewOverview: {"DHT results", "12.5/s", "several sessions"},
		viewCharts:   {"data-query=\"telemetry\"", "/admin/api/crawlers/" + crawlerUUID + "/series", "several sessions"},
		viewDetails: {"reporting", "0.8.0", "63b2585c", "linux/amd64", "12.5/s", "1.0 GiB", "behind the database clock",
			"several sessions", "203.0.113.7", "2026-01-01 00:00 UTC"},
	} {
		page := renderCrawler(t, view, detail())
		for _, w := range want {
			if !strings.Contains(page, w) {
				t.Errorf("view %s lacks %q", view, w)
			}
		}
		if !strings.Contains(page, `aria-current="page">`+strings.ToUpper(view[:1])+view[1:]) {
			t.Errorf("view %s: its sub-tab is not the current page", view)
		}
		body := section(t, page, map[string]string{viewOverview: "overview", viewCharts: "charts", viewDetails: "telemetry"}[view])
		if m := addressLike.FindString(body); m != "" {
			t.Errorf("view %s: the telemetry sections contain %q", view, m)
		}
	}
	// The summary line carries the address, the states and the version, on every view.
	for _, view := range []string{viewOverview, viewCharts, viewDetails} {
		page := renderCrawler(t, view, detail())
		i := strings.Index(page, `class="summary-line"`)
		if i < 0 {
			t.Fatalf("view %s: no summary line", view)
		}
		line := page[i : i+strings.Index(page[i:], "</ul>")]
		for _, w := range []string{"active", "telemetry reporting", "up 1 h 0 min", "version 0.8.0", "203.0.113.7"} {
			if !strings.Contains(line, w) {
				t.Errorf("view %s: the summary line lacks %q: %s", view, w, line)
			}
		}
	}
	// Unavailable telemetry: the state and the reason, no charts, no tiles, on every view.
	d := detail()
	d.Telemetry = stats.CrawlerTelemetry{State: stats.TelemetryUnavailable, Problem: "The web database role lacks privileges on the crawler telemetry tables"}
	for _, view := range []string{viewOverview, viewCharts, viewDetails} {
		page := renderCrawler(t, view, d)
		if !strings.Contains(page, "lacks privileges on the crawler telemetry tables") {
			t.Errorf("view %s does not say why telemetry is unavailable", view)
		}
		if strings.Contains(page, "data-chart=") || strings.Contains(page, "data-tile=") {
			t.Errorf("view %s shows charts or tiles without telemetry", view)
		}
		if !strings.Contains(page, "telemetry unavailable") {
			t.Errorf("view %s: the summary line does not carry the telemetry state", view)
		}
	}
}

// A view shows its own sections and no others.
func TestCrawlerViewsAreDisjoint(t *testing.T) {
	marks := map[string]string{viewOverview: `id="overview"`, viewCharts: `id="charts"`, viewDetails: `id="registry"`}
	for view := range marks {
		page := renderCrawler(t, view, detail())
		for other, mark := range marks {
			if has := strings.Contains(page, mark); has != (other == view) {
				t.Errorf("view %s: section %s present = %v", view, mark, has)
			}
		}
	}
	// The scripts the charts need are on the page; the details view has no chart cards.
	if strings.Contains(renderCrawler(t, viewDetails, detail()), "data-chart=") {
		t.Error("the details view has chart cards")
	}
}

func TestParseCrawlerView(t *testing.T) {
	for q, want := range map[string]string{"": viewOverview, "view=overview": viewOverview, "view=charts": viewCharts, "view=details": viewDetails} {
		v, _ := url.ParseQuery(q)
		if got, ok := parseCrawlerView(v); !ok || got != want {
			t.Errorf("%q: %q %v, want %q", q, got, ok, want)
		}
	}
	for _, q := range []string{"view=", "view=Charts", "view=other", "view=charts&view=details", "view=charts&x=1", "x=1", "range=day"} {
		v, _ := url.ParseQuery(q)
		if got, ok := parseCrawlerView(v); ok {
			t.Errorf("%q accepted as %q", q, got)
		}
	}
}

// An unknown view is refused before anything is read.
func TestCrawlerPageRefusesAnUnknownView(t *testing.T) {
	srv := newServer(t)
	srv.Router().SetGuard(server.Admin, withPrincipal)
	srv.Router().SetGuard(server.AdminJSON, withPrincipal)
	srv.Router().SetGuard(server.AdminForm, withPrincipal)
	Install(srv, stats.NewService(nil), data.New(nil), TrackerCheck{}, nil, Actions{Manager: manage.New(manage.Config{})})
	for _, q := range []string{"?view=other", "?view=charts&view=details", "?x=1",
		"?view=charts&%zz", "?view=%zz", "?view=details;x=1", "?view=charts&view=%zz"} {
		req := httptest.NewRequest("GET", "https://magnet.example.org/admin/crawlers/"+crawlerUUID+q, nil)
		req.RemoteAddr = "203.0.113.9:1"
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, rec.Code)
		}
	}
}

// Current values are grouped like the charts; a rate without activity is left out, a gauge
// that was not measured is a dash, and a tile never turns a missing value into zero.
func TestCurrentValuesAndTiles(t *testing.T) {
	if len(stats.TelemetryGroups) != int(telemetry.NumGroups) {
		t.Fatalf("%d chart groups, %d inventory groups", len(stats.TelemetryGroups), telemetry.NumGroups)
	}
	d := detail()
	d.Telemetry.Rates = []stats.CurrentRate{{Key: "dht_results", Value: 12.5}, {Key: "dht_bootstraps", Value: 0}, {Key: "send_acked", Value: 3}, {Key: "cpu_ms", Value: 350}}
	l := d.Telemetry.Latest
	active, limit := int64(50), int64(200)
	l.GaugeLast[telemetry.GaugeIndex("leech_active")] = &active
	l.Config[telemetry.ConfigIndex("leech_max_active")] = limit

	groups := currentValues(d.Telemetry, l)
	if len(groups) == 0 || groups[0].Title != "DHT" {
		t.Fatalf("groups: %+v", groups)
	}
	var dht []string
	for _, it := range groups[0].Items {
		dht = append(dht, it.Label)
	}
	if got := strings.Join(dht, ","); !strings.Contains(got, "dht results") || strings.Contains(got, "bootstraps") || !strings.Contains(got, "dht routing table nodes") {
		t.Errorf("DHT items: %s", got)
	}
	for _, g := range groups {
		for _, it := range g.Items {
			if it.Label == "queue records" && it.Value != dash {
				t.Errorf("an unmeasured gauge shows %q", it.Value)
			}
		}
	}

	tiles := map[string]string{}
	for _, tl := range statTiles(d.Telemetry, l) {
		tiles[tl.Key] = tl.Value
	}
	for k, want := range map[string]string{
		"dht_results": "12.5/s", "send_acked": "3.0/s", "cpu": "0.35 cores", "saturation": "25 % (50 of 200)",
		"enqueue_appended": dash, "queue_records": dash, "rss_bytes": dash,
	} {
		if tiles[k] != want {
			t.Errorf("tile %s = %q, want %q", k, tiles[k], want)
		}
	}
	// No rates at all (every recent minute had several sessions): rates are dashes, not zero.
	d.Telemetry.Rates, d.Telemetry.RatesAt = nil, time.Time{}
	for _, tl := range statTiles(d.Telemetry, l) {
		if tl.Key == "dht_results" && tl.Value != dash {
			t.Errorf("without rates the DHT tile shows %q", tl.Value)
		}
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
		out.Lines = append(out.Lines, telemetryLineJSON{l.Key, l.Label, l.Unit, l.Group, l.Stack, l.Alert, l.Values, l.Counts, l.Min, l.Max})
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
	page := renderCrawler(t, viewDetails, d)
	for _, want := range []string{"203613264 days", "3652 days", "30092 days behind the database clock"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, view := range []string{viewOverview, viewCharts, viewDetails} {
		if regexp.MustCompile(`>\s*-\d`).MatchString(renderCrawler(t, view, d)) {
			t.Errorf("view %s renders a negative number", view)
		}
	}
	l.ClockSkewMs = telemetry.ClockSkewMax
	if page := renderCrawler(t, viewDetails, d); !strings.Contains(page, "30092 days ahead of the database clock") {
		t.Error("the largest positive skew")
	}
}

// A crawler that never reported has the state "no telemetry": the summary line names it once.
func TestSummaryLineNamesTheTelemetryStateOnce(t *testing.T) {
	d := detail()
	d.Telemetry = stats.CrawlerTelemetry{State: stats.TelemetryNone}
	pg := buildCrawlerDetail(chrome{Chrome: ui.Chrome{IsAdmin: true}, Tabs: tabs("crawlers"), Tab: "crawlers"}, viewOverview, d, stats.Freshness{FetchedAt: time.Now()}, time.Now())
	var texts []string
	for _, it := range pg.Summary {
		texts = append(texts, it.Text)
	}
	if got := strings.Join(texts, " | "); !strings.Contains(got, "no telemetry") || strings.Contains(got, "telemetry no telemetry") {
		t.Errorf("summary line: %s", got)
	}
}
