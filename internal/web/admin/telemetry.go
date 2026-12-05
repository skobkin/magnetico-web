package admin

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/problem"
	"github.com/skobkin/magnetico-web/internal/web/server"
)

// The crawler page and its telemetry series (docs/specs/crawler-telemetry-v1.md
// §8). Telemetry data shows counts, rates, gauges, the version and numeric
// configuration only: never an address, a URL or a path. The registry and
// activity header is the existing authorised information (web-v1 §6.1.2).

func (h *Handlers) installTelemetry(rt *server.Router) {
	rt.Handle("GET /admin/crawlers/{id}", server.KindRequest, server.Admin, http.HandlerFunc(h.crawlerPage))
	rt.Handle("GET /admin/api/crawlers/{id}/series", server.KindRequest, server.AdminJSON, http.HandlerFunc(h.telemetrySeriesJSON))
}

var canonicalUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type kv struct{ Label, Value string }

type telemetryCard struct {
	Key, Title string
	Wide       bool
}

// The views of the crawler page: one section set per view, chosen by ?view=.
const (
	viewOverview = "overview"
	viewCharts   = "charts"
	viewDetails  = "details"
)

var crawlerViews = []struct{ key, label string }{
	{viewOverview, "Overview"}, {viewCharts, "Charts"}, {viewDetails, "Details"},
}

// kvGroup is a titled set of fields.
type kvGroup struct {
	Title string
	Items []kv
}

// statTile is one headline value of the overview. Its value is rendered by
// the server, so the page is complete without JavaScript. Key is the key of
// its line in the series of the chart group Group, which draws its sparkline.
type statTile struct{ Key, Group, Label, Value string }

// summaryItem is one entry of the line under the crawler name.
type summaryItem struct{ Text, Class string }

var telemetryTitles = map[string]string{
	"dht": "DHT", "precheck": "Existence prechecks", "retrieval": "Metadata retrieval", "queue": "Local queue",
	"delivery": "Delivery", "egress": "Egress filtering", "runtime": "Runtime", "telemetry": "Telemetry",
}

type crawlerDetailPage struct {
	chrome
	View, Version               string
	ViewTabs                    []tab
	Summary                     []summaryItem
	Tiles                       []statTile
	Current                     []kvGroup
	Problem                     string
	ID, Name, State, StateClass string
	Created, Disabled           string
	Connected                   bool
	LastSeen                    tipped
	LastIP                      string
	Received, Enqueued, Bytes   tipped
	Rejected                    tipped
	StatsAvailable              bool

	Telemetry, TelemetryClass string
	TelemetryProblem          string
	HasLatest                 bool
	LastReport, ReportedAt    string
	Uptime, SessionStart      string
	ClockSkew                 string
	Receipt                   []kv
	MultiSession              bool
	Build                     []kv
	Config                    []kv
	RatesAt                   string
	Charts                    []telemetryCard
	Stale                     bool
	FetchedAt                 string
	// The management controls (crawleractions.go). NoChange says why there are
	// none; Enable is the POST target of "Enable crawler", empty if enabled.
	Actions  []confirmation
	Enable   string
	NoChange string
}

func telemetryClass(s stats.TelemetryState) string {
	switch s {
	case stats.TelemetryReporting:
		return "ok"
	case stats.TelemetryStale, stats.TelemetryNotReporting:
		return "warning"
	case stats.TelemetryUnavailable:
		return "error"
	}
	return "pending"
}

func (h *Handlers) crawlerPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	id := r.PathValue("id")
	// URL.Query() drops a malformed pair, so "?view=%zz" or "?view=details;x=1" would be served as
	// the overview: the raw query is parsed here, and a malformed one is refused like any other
	// parameter the page does not know.
	q, qerr := url.ParseQuery(r.URL.RawQuery)
	view, ok := parseCrawlerView(q)
	if !canonicalUUID.MatchString(id) || !ok || qerr != nil {
		h.badRequest(w, r)
		return
	}
	d, f, err := h.stats.Crawler(r.Context(), p, id)
	switch {
	case errors.Is(err, stats.ErrNotFound):
		noStore(w)
		h.srv.ErrorPage(w, r, http.StatusNotFound)
		return
	case err != nil:
		h.unavailable(w, r, err)
		return
	}
	pg := buildCrawlerDetail(withNotice(h.chrome(r, "crawlers"), r), view, d, f, time.Now())
	if !h.crawlerControls(w, r, p, &pg) {
		return
	}
	h.render(w, r, http.StatusOK, "admin_crawler", pg)
}

// parseCrawlerView reads ?view= strictly: absent means the overview; an unknown
// value, a repeated one or any other parameter is refused.
func parseCrawlerView(q url.Values) (string, bool) {
	view := viewOverview
	for k, v := range q {
		switch {
		case len(v) != 1:
			return "", false
		case k == "view":
			view = v[0]
		case k != "done": // the notice of the change that led here
			return "", false
		}
	}
	for _, c := range crawlerViews {
		if c.key == view {
			return view, true
		}
	}
	return "", false
}

// fmtSeconds renders a non-negative number of seconds like fmtDuration, in
// integer arithmetic: an accepted gauge in seconds (up to 2^44) does not fit
// a time.Duration, which holds about 292 years.
func fmtSeconds(s int64) string {
	switch {
	case s < 0:
		return "0 s"
	case s < 120:
		return fmt.Sprintf("%d s", s)
	case s < 3600:
		return fmt.Sprintf("%d min", s/60)
	case s < 48*3600:
		return fmt.Sprintf("%d h %d min", s/3600, s/60%60)
	}
	return fmt.Sprintf("%d days", s/86400)
}

func fmtMs(ms int64) string { return fmtSeconds(ms / 1000) }

func buildCrawlerDetail(c chrome, view string, d stats.CrawlerDetail, f stats.Freshness, now time.Time) (pg crawlerDetailPage) {
	defer func() {
		if pg.Problem == "" {
			pg.Summary = summaryLine(pg)
		}
	}()
	pg = crawlerDetailPage{chrome: c, View: view, Stale: f.Stale, FetchedAt: readAt(f.FetchedAt), StatsAvailable: d.StatsAvailable}
	if d.Ingest.State != stats.IngestOK {
		pg.Problem = ingestProblem("crawler registry", d.Ingest)
		return pg
	}
	cr := d.Crawler
	pg.ID, pg.Name, pg.Created = cr.ID, cr.Name, ts(cr.CreatedAt)
	for _, v := range crawlerViews {
		href := "/admin/crawlers/" + cr.ID
		if v.key != viewOverview {
			href += "?view=" + v.key
		}
		pg.ViewTabs = append(pg.ViewTabs, tab{Label: v.label, Href: href, Active: v.key == view})
	}
	if cr.DisabledAt != nil {
		pg.Disabled = ts(*cr.DisabledAt)
	}
	switch cr.ActivityClass(d.StatsAvailable) {
	case stats.ActivityActive:
		pg.State, pg.StateClass = "active", "ok"
	case stats.ActivityInactive:
		pg.State, pg.StateClass = "inactive", "warning"
	case stats.ActivityNever:
		pg.State, pg.StateClass = "never connected", "pending"
	case stats.ActivityDisabled:
		pg.State, pg.StateClass = "disabled", "error"
	default:
		pg.State, pg.StateClass = "activity unavailable", "pending"
	}
	if a := cr.Activity; a != nil {
		pg.Connected = true
		pg.LastSeen, pg.LastIP = relTime(a.LastSeen, now), orDash(a.LastIP)
		pg.Received, pg.Enqueued, pg.Bytes, pg.Rejected = tipCount(a.Received), tipCount(a.Enqueued), tipBytes(a.BytesBody), tipCount(a.Rejected)
	}

	t := d.Telemetry
	pg.Telemetry, pg.TelemetryClass, pg.TelemetryProblem = t.State.String(), telemetryClass(t.State), t.Problem
	if t.State == stats.TelemetryUnavailable {
		return pg
	}
	for _, g := range stats.TelemetryGroups {
		pg.Charts = append(pg.Charts, telemetryCard{Key: g, Title: telemetryTitles[g]})
	}
	if rc := t.Receipt; rc != nil {
		labels := map[string]string{
			"reports_stored": "stored", "reports_duplicate": "duplicate", "reports_stale": "stale", "reports_rebaselined": "rebaselined",
			"reports_after_end": "after the end of a session", "reports_missing": "missing (sequence gaps)",
			"reports_refused_sessions": "refused (session limits)", "reports_rate_limited": "rate limited", "counter_resets": "counter resets",
		}
		for _, k := range opstats.TelemetryReceiptCounters {
			pg.Receipt = append(pg.Receipt, kv{labels[k], groupDigits(rc.Counts[k])})
		}
	}
	pg.MultiSession = t.MultiSession24h
	l := t.Latest
	if l == nil {
		return pg
	}
	pg.HasLatest = true
	pg.LastReport = fmtDuration(l.Age) + " ago"
	pg.ReportedAt = l.LastReportAt.Format("2006-01-02 15:04:05 UTC")
	pg.Uptime, pg.SessionStart = fmtMs(l.UptimeMs), l.SessionStartedAt.Format("2006-01-02 15:04:05 UTC")
	if l.ClockSkewMs > 5000 || l.ClockSkewMs < -5000 {
		dir := "ahead of"
		if l.ClockSkewMs < 0 {
			dir = "behind"
		}
		pg.ClockSkew = fmt.Sprintf("the crawler's clock is %s %s the database clock", fmtMs(abs(l.ClockSkewMs)), dir)
	}
	pg.Version = l.Build.Version
	pg.Build = []kv{{"version", l.Build.Version}, {"commit", l.Build.Commit}, {"Go", l.Build.Go}, {"platform", l.Build.OS + "/" + l.Build.Arch}}
	for i, k := range telemetry.Config {
		v := l.Config[i]
		val := groupDigits(v)
		switch {
		case k.Kind == telemetry.ConfigBool:
			val = map[bool]string{true: "yes", false: "no"}[v != 0]
		case k.Kind == telemetry.ConfigLogLevel && v >= 0 && int(v) < len(telemetry.LogLevels):
			val = telemetry.LogLevels[v]
		case k.Key == "queue_max_bytes":
			val = bytesIEC(v)
		}
		pg.Config = append(pg.Config, kv{strings.ReplaceAll(k.Key, "_", " "), val})
	}
	if len(t.Rates) > 0 {
		pg.RatesAt = t.RatesAt.Format("2006-01-02 15:04 UTC")
	}
	pg.Current = currentValues(t, l)
	pg.Tiles = statTiles(t, l)
	return pg
}

// groupTitle is the title of an inventory group; the groups are numbered in
// the order of stats.TelemetryGroups (stats.TestTelemetryChartGroupsFollowTheInventoryGroups
// pins that every chart line sits in the group of its inventory metric).
func groupTitle(g telemetry.Group) string { return telemetryTitles[stats.TelemetryGroups[g]] }

// gaugeValue formats the last value of a gauge by its unit; nil is not measured.
func gaugeValue(g telemetry.Metric, v *int64) string {
	if v == nil {
		return dash
	}
	switch g.Unit {
	case "bytes":
		return bytesIEC(*v)
	case "s":
		return fmtSeconds(*v)
	}
	return groupDigits(*v)
}

// currentValues lists the rates of the newest usable minute (counters without
// activity are left out) and the gauges of the last report, by chart group.
func currentValues(t stats.CrawlerTelemetry, l *stats.TelemetryLatest) []kvGroup {
	items := make([][]kv, telemetry.NumGroups)
	group := map[string]telemetry.Group{}
	for _, c := range telemetry.Counters {
		group[c.Key] = c.Group
	}
	for _, rt := range t.Rates {
		if rt.Value == 0 {
			continue
		}
		g := group[rt.Key]
		items[g] = append(items[g], kv{strings.ReplaceAll(rt.Key, "_", " "), fmtRate(rt.Value)})
	}
	for i, g := range telemetry.Gauges {
		items[g.Group] = append(items[g.Group], kv{strings.ReplaceAll(g.Key, "_", " "), gaugeValue(g, l.GaugeLast[i])})
	}
	var out []kvGroup
	for g := telemetry.Group(0); g < telemetry.NumGroups; g++ {
		if len(items[g]) > 0 {
			out = append(out, kvGroup{Title: groupTitle(g), Items: items[g]})
		}
	}
	return out
}

// statTiles are the headline values of the overview: the rate of the newest
// usable minute, or the last gauge. A value that was not measured is a dash,
// never zero.
func statTiles(t stats.CrawlerTelemetry, l *stats.TelemetryLatest) []statTile {
	rate := map[string]float64{}
	for _, r := range t.Rates {
		rate[r.Key] = r.Value
	}
	perSecond := func(key string) string {
		if v, ok := rate[key]; ok {
			return fmtRate(v)
		}
		return dash
	}
	gauge := func(key string) (telemetry.Metric, *int64) {
		i := telemetry.GaugeIndex(key)
		return telemetry.Gauges[i], l.GaugeLast[i]
	}
	last := func(key string) string {
		g, v := gauge(key)
		return gaugeValue(g, v)
	}
	saturation := dash
	if _, active := gauge("leech_active"); active != nil {
		if limit := l.Config[telemetry.ConfigIndex("leech_max_active")]; limit > 0 {
			saturation = fmt.Sprintf("%.0f %% (%s of %s)", float64(*active)*100/float64(limit), groupDigits(*active), groupDigits(limit))
		}
	}
	cpu := dash
	if v, ok := rate["cpu_ms"]; ok {
		cpu = fmt.Sprintf("%.2f cores", v/1000)
	}
	return []statTile{
		{"dht_results", "dht", "DHT results", perSecond("dht_results")},
		{"retrieval_succeeded", "retrieval", "Metadata retrieved", perSecond("retrieval_succeeded")},
		{"enqueue_appended", "queue", "Appended to the queue", perSecond("enqueue_appended")},
		{"send_acked", "delivery", "Acknowledged by the server", perSecond("send_acked")},
		{"queue_records", "queue", "Queued records", last("queue_records")},
		{"delivery_oldest_age_s", "delivery", "Oldest queued record", last("delivery_oldest_age_s")},
		{"saturation", "retrieval", "Retrieval saturation", saturation},
		{"cpu", "runtime", "CPU", cpu},
		{"rss_bytes", "runtime", "Resident memory", last("rss_bytes")},
	}
}

// summaryLine is the line under the crawler name: the states and the few
// facts an administrator looks for first. Text carries every state; the class
// only colours it.
func summaryLine(pg crawlerDetailPage) []summaryItem {
	out := []summaryItem{{Text: pg.State, Class: pg.StateClass}}
	if pg.Connected {
		out = append(out, summaryItem{Text: "seen " + pg.LastSeen.Text})
	}
	state := "telemetry " + pg.Telemetry
	if pg.Telemetry == stats.TelemetryNone.String() {
		state = pg.Telemetry // already "no telemetry"
	}
	out = append(out, summaryItem{Text: state, Class: pg.TelemetryClass})
	if pg.HasLatest {
		out = append(out, summaryItem{Text: "up " + pg.Uptime}, summaryItem{Text: "version " + pg.Version})
	}
	if pg.Connected {
		out = append(out, summaryItem{Text: pg.LastIP})
	}
	return out
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func fmtRate(v float64) string {
	switch {
	case v >= 100:
		return fmt.Sprintf("%.0f/s", v)
	case v >= 1:
		return fmt.Sprintf("%.1f/s", v)
	}
	return fmt.Sprintf("%.3f/s", v)
}

// ---- JSON ---------------------------------------------------------------------------

type telemetryLineJSON struct {
	Key    string     `json:"key"`
	Label  string     `json:"label"`
	Unit   string     `json:"unit"`
	Group  string     `json:"group"`
	Stack  bool       `json:"stack,omitempty"`
	Alert  bool       `json:"alert,omitempty"`
	Values []*float64 `json:"values"`
	Counts []*int64   `json:"counts,omitempty"`
	Min    []*int64   `json:"min,omitempty"`
	Max    []*int64   `json:"max,omitempty"`
}

// telemetrySeriesJSON has the shape of the statistics series (admin.js draws
// both): granularity is the range, period the end, partial the open bucket.
type telemetrySeriesJSON struct {
	Chart       string              `json:"chart"`
	Granularity string              `json:"granularity"`
	Resolution  string              `json:"resolution"`
	Period      string              `json:"period"`
	Previous    string              `json:"previous,omitempty"`
	Next        string              `json:"next,omitempty"`
	Buckets     []string            `json:"buckets"`
	Partial     []bool              `json:"partial"`
	Notes       [][]string          `json:"notes"`
	Lines       []telemetryLineJSON `json:"lines"`
	Freshness   freshnessJSON       `json:"freshness"`
}

func (h *Handlers) telemetrySeriesJSON(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, true)
	if !ok {
		return
	}
	bad := func() {
		problem.Write(w, problem.Problem{Slug: problem.InvalidParameter, Title: "Invalid parameter", Status: http.StatusBadRequest,
			Detail: "the id is a crawler UUID; group is one of " + strings.Join(stats.TelemetryGroups, ", ") +
				"; range is hour, day, week, month or year; end is optional, an RFC 3339 UTC time aligned to the range's resolution."})
	}
	id := r.PathValue("id")
	qv := r.URL.Query()
	for k := range qv {
		if k != "group" && k != "range" && k != "end" {
			bad()
			return
		}
	}
	get := func(k string, max int) (string, bool) {
		vs := qv[k]
		if len(vs) > 1 || len(vs) == 1 && len(vs[0]) > max {
			return "", false
		}
		if len(vs) == 0 {
			return "", true
		}
		return vs[0], true
	}
	group, ok1 := get("group", maxParam)
	rng, ok2 := get("range", maxParam)
	end, ok3 := get("end", 32)
	if !canonicalUUID.MatchString(id) || !ok1 || !ok2 || !ok3 || group == "" || rng == "" {
		bad()
		return
	}
	d, _, err := h.stats.Crawler(r.Context(), p, id)
	switch {
	case errors.Is(err, stats.ErrNotFound):
		problem.Write(w, problem.Problem{Slug: problem.NotFound, Title: "No such crawler", Status: http.StatusNotFound})
		return
	case err != nil:
		h.unavailableJSON(w, r, err)
		return
	case d.Ingest.State != stats.IngestOK:
		h.unavailableJSON(w, r, errors.New("ingest schema unavailable"))
		return
	}
	s, f, err := h.stats.TelemetrySeries(r.Context(), p, stats.TelemetryQuery{CrawlerID: id, Group: group, Range: rng, End: end})
	var tu *stats.TelemetryUnavailableError
	switch {
	case err == nil:
	case errors.As(err, &tu):
		// Unreadable telemetry is a 503, never an empty series (an empty 200
		// is a successful read without observations); a cached series of the
		// query would have been returned instead, marked stale.
		if r.Context().Err() != nil {
			return
		}
		cause := "not_readable"
		if c := tu.Unwrap(); c != nil {
			cause = errType(c)
		}
		h.srv.Logger().Warn("admin telemetry unavailable", "request_id", server.RequestID(r.Context()), "error_type", cause)
		problem.Write(w, problem.Problem{Slug: problem.TemporarilyBusy, Title: "Crawler telemetry unavailable", Status: http.StatusServiceUnavailable,
			Detail: tu.Detail, RetryAfterSeconds: 30})
		return
	case errors.Is(err, stats.ErrBadQuery):
		bad()
		return
	case errors.Is(err, stats.ErrPeriodOutOfRange):
		problem.Write(w, problem.Problem{Slug: problem.NotFound, Title: "No data for that period", Status: http.StatusNotFound})
		return
	default:
		h.unavailableJSON(w, r, err)
		return
	}
	out := telemetrySeriesJSON{Chart: group, Granularity: rng, Resolution: s.Resolution, Period: s.Query.End,
		Previous: s.Previous, Next: s.Next, Partial: s.Open, Notes: s.Notes, Freshness: freshJSON(f)}
	if out.Period == "" {
		out.Period = "latest"
	}
	for _, b := range s.Buckets {
		out.Buckets = append(out.Buckets, b.UTC().Format(time.RFC3339))
	}
	for _, l := range s.Lines {
		out.Lines = append(out.Lines, telemetryLineJSON{l.Key, l.Label, l.Unit, l.Group, l.Stack, l.Alert, l.Values, l.Counts, l.Min, l.Max})
	}
	writeJSON(w, out)
}
