package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/crawlercred"
	"github.com/skobkin/magnetico-web/internal/ingest/pgqueue"
	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/persistence"
)

// The cluster is bootstrapped lazily: the tests of this package that use no
// database start none.
func TestMain(m *testing.M) { os.Exit(pgtest.RunTests(m)) }

type seriesClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *seriesClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *seriesClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type seriesAnswer struct {
	status int
	header http.Header
	body   map[string]any
}

// Unreadable telemetry is a 503 with a controlled Problem, never an empty
// series; an empty 200 is a successful read without observations; a cached
// series of the query is served instead of the 503, labelled stale (review
// of #72). The statistics series route keeps its own behaviour.
func TestTelemetrySeriesRouteDistinguishesUnavailableFromEmpty(t *testing.T) {
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	for _, init := range []func(context.Context, string) error{persistence.InitSchema, pgqueue.InitSchema, opstats.InitSchema} {
		if err := init(ctx, dsn); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%.80s: %v", sql, err)
		}
	}
	c, err := crawlercred.New(admin).Add(ctx, "tele")
	if err != nil {
		t.Fatal(err)
	}
	// A web role that reads everything, until its telemetry grants are revoked.
	role := pgtest.QuoteIdent("web_" + pgtest.RandomSuffix())
	exec(`CREATE ROLE ` + role + ` LOGIN`)
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, `DROP OWNED BY `+role)
		_, _ = admin.Exec(ctx, `DROP ROLE `+role)
	})
	exec(`GRANT USAGE ON SCHEMA magnetico_stats, magnetico_ingest TO ` + role)
	exec(`GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_stats, magnetico_ingest TO ` + role)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = strings.Trim(role, `"`)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	clk := &seriesClock{t: time.Now().UTC()}
	srv := newServer(t)
	srv.Router().SetGuard(server.Admin, withPrincipal)
	srv.Router().SetGuard(server.AdminJSON, withPrincipal)
	srv.Router().SetGuard(server.AdminForm, withPrincipal)
	Install(srv, stats.NewService(pool, stats.WithClock(clk.now)), data.New(nil), TrackerCheck{}, nil, Actions{Manager: manage.New(manage.Config{})})
	get := func(path string) seriesAnswer {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		a := seriesAnswer{status: rec.Code, header: rec.Header()}
		if err := json.Unmarshal(rec.Body.Bytes(), &a.body); err != nil {
			t.Fatalf("%s: %d %q", path, rec.Code, rec.Body.String())
		}
		return a
	}
	hour := "/admin/api/crawlers/" + c.ID + "/series?group=dht&range=hour"
	day := "/admin/api/crawlers/" + c.ID + "/series?group=dht&range=day"
	stale := func(a seriesAnswer) any { return a.body["freshness"].(map[string]any)["stale"] }

	// A successful read without observations: 200, every value null, fresh.
	a := get(hour)
	if a.status != http.StatusOK || stale(a) != false {
		t.Fatalf("empty read: %d %v", a.status, a.body)
	}
	for _, l := range a.body["lines"].([]any) {
		for _, v := range l.(map[string]any)["values"].([]any) {
			if v != nil {
				t.Fatalf("a value without observations: %v", l)
			}
		}
	}
	// Lines that raise a problem badge say so; the others do not carry the field at all.
	alerts := map[string]bool{}
	for _, l := range a.body["lines"].([]any) {
		m := l.(map[string]any)
		alerts[m["key"].(string)] = m["alert"] == true
	}
	if !alerts["dht_udp_read_errors"] || !alerts["dht_udp_write_errors"] || alerts["dht_results"] || alerts["dht_routing_table_nodes"] {
		t.Fatalf("alert flags of the DHT group: %v", alerts)
	}
	// Every line the overview reads exists in the series of its group: the tiles' sparklines and
	// the pipeline's steps (their keys are read from admin.js, so a rename on either side fails here).
	lineKeys := func(group string) map[string]bool {
		out := map[string]bool{}
		a := get("/admin/api/crawlers/" + c.ID + "/series?group=" + group + "&range=hour")
		if a.status != http.StatusOK {
			t.Fatalf("group %s: %d", group, a.status)
		}
		for _, l := range a.body["lines"].([]any) {
			out[l.(map[string]any)["key"].(string)] = true
		}
		return out
	}
	for _, tl := range statTiles(stats.CrawlerTelemetry{}, &stats.TelemetryLatest{}) {
		if !lineKeys(tl.Group)[tl.Key] {
			t.Errorf("tile %s: no line %q in the %s series", tl.Label, tl.Key, tl.Group)
		}
	}
	js, err := os.ReadFile("../ui/static/admin.js")
	if err != nil {
		t.Fatal(err)
	}
	block := string(js)
	block = block[strings.Index(block, "var PIPELINE = ["):]
	block = block[:strings.Index(block, "\n  ];")]
	steps := strings.Split(block, `{ key: "`)[1:]
	if len(steps) != 6 {
		t.Fatalf("%d pipeline steps in admin.js, want 6", len(steps))
	}
	quoted := regexp.MustCompile(`"([A-Za-z_0-9]+)"`)
	for _, st := range steps {
		group := regexp.MustCompile(`group: "([a-z]+)"`).FindStringSubmatch(st)[1]
		keys := regexp.MustCompile(`(?s)keys: \[([^\]]*)\]`).FindStringSubmatch(st)[1]
		var want []string
		for _, m := range quoted.FindAllStringSubmatch(keys, -1) {
			want = append(want, m[1])
		}
		for _, m := range regexp.MustCompile(`\["([A-Za-z_0-9]+)", "`).FindAllStringSubmatch(st, -1) {
			want = append(want, m[1])
		}
		have := lineKeys(group)
		for _, k := range want {
			if !have[k] {
				t.Errorf("pipeline step %.20s: no line %q in the %s series", st, k, group)
			}
		}
	}
	// The statistics series route, for comparison afterwards.
	statsBefore := get("/admin/api/series?chart=throughput&g=day")

	// The telemetry tables become unreadable for the web role.
	var tables []string
	for _, n := range opstats.GroupTableNames(opstats.GroupTelemetry) {
		tables = append(tables, "magnetico_stats."+n)
	}
	exec(`REVOKE SELECT ON ` + strings.Join(tables, ", ") + ` FROM ` + role)
	clk.add(2 * time.Minute) // past the series cache's TTL

	// The cached series of the query: 200, labelled stale.
	a = get(hour)
	if a.status != http.StatusOK || stale(a) != true {
		t.Fatalf("last known good: %d %v", a.status, a.body)
	}
	// An uncached query: 503 with the controlled Problem, no series.
	a = get(day)
	if a.status != http.StatusServiceUnavailable || a.header.Get("Retry-After") == "" ||
		!strings.HasPrefix(a.header.Get("Content-Type"), "application/problem+json") {
		t.Fatalf("unavailable: %d %v %v", a.status, a.header, a.body)
	}
	if a.body["type"] != "urn:magnetico:problem:temporarily-unavailable" || a.body["title"] != "Crawler telemetry unavailable" || a.body["lines"] != nil {
		t.Fatalf("problem: %v", a.body)
	}
	detail, _ := a.body["detail"].(string)
	for _, bad := range []string{"SELECT", "permission", "pgx", "SQLSTATE", "postgres", "magnetico_stats."} {
		if strings.Contains(detail, bad) {
			t.Fatalf("the detail carries %q: %s", bad, detail)
		}
	}
	// The statistics series route is unchanged by unreadable telemetry.
	if s := get("/admin/api/series?chart=throughput&g=day"); s.status != statsBefore.status || s.status != http.StatusOK {
		t.Fatalf("the statistics series: %d, before %d", s.status, statsBefore.status)
	}
}
