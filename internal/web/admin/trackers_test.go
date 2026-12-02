package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/ui"
)

func ptr[T any](v T) *T { return &v }

// The trackers page shows each tracker's latest availability check: a badge
// by outcome and failure streak, the detail as a tooltip, relative times, and
// the notices about the scheduled check.
func TestTrackersPageShowsTheAvailabilityCheck(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	day := now.Add(-time.Hour)
	rows := []data.TrackerRow{
		{Position: 1, URL: "udp://a.example.org:6969/announce", Outcome: ptr("ok"), CheckedAt: &day, LastOKAt: &day, LatencyMS: ptr(int32(41)), Attempts: 2},
		{Position: 2, URL: "udp://b.example.org:6969/announce", Outcome: ptr("timeout"), Detail: ptr("no reply"), CheckedAt: &day, LastOKAt: ptr(now.Add(-72 * time.Hour)), Attempts: 3, Failures: 1},
		{Position: 3, URL: "http://c.example.org/announce", Outcome: ptr("dns_error"), Detail: ptr("the host name does not exist"), CheckedAt: &day, Attempts: 3, Failures: 4},
		{Position: 4, URL: "udp://10.0.0.1:6969/announce", Outcome: ptr("refused"), CheckedAt: &day, Attempts: 1, Failures: 1},
		{Position: 5, URL: "wss://d.example.org/announce", Outcome: ptr("unsupported"), Detail: ptr("WebSocket trackers are not checked"), CheckedAt: &day, Attempts: 1},
		{Position: 6, URL: "udp://new.example.org:1/announce"},
	}
	tc := TrackerCheck{Enabled: true, Interval: 24 * time.Hour}
	pg := buildTrackersPage(chrome{Chrome: ui.Chrome{IsAdmin: true}, Tab: "trackers", Tabs: tabs("trackers")}, rows, tc, now)
	want := []struct{ status, class, failures, lastOK string }{
		{"answers (attempt 2)", "ok", "0", "1h ago"},
		{"no reply", "warning", "1", "3d ago"},
		{"DNS error", "error", "4", "never"},
		{"refused address", "error", "1", "never"},
		{"not checked", "pending", dash, dash},
		{"never checked", "pending", dash, dash},
	}
	for i, w := range want {
		v := pg.Items[i]
		if v.Status != w.status || v.StatusClass != w.class || v.Failures != w.failures || v.LastOK.Text != w.lastOK {
			t.Errorf("row %d: %+v, want %+v", i+1, v, w)
		}
	}
	if pg.Items[0].Latency != "41 ms" || pg.Items[1].Title != "no reply" || pg.Items[5].Checked.Text != dash {
		t.Errorf("rows %+v", pg.Items)
	}
	if pg.CheckDisabled || pg.NeverChecked || pg.StaleSince != "" {
		t.Fatalf("notices on a fresh page: %+v", pg)
	}

	srv := newServer(t)
	rec := httptest.NewRecorder()
	if err := srv.Renderer().Render(rec, http.StatusOK, "admin_trackers", pg); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, s := range []string{`<span class="status warning tip" title="no reply">no reply</span>`, "answers (attempt 2)", "41 ms", "never checked", "Failed runs"} {
		if !strings.Contains(body, s) {
			t.Errorf("page lacks %q", s)
		}
	}
	for _, s := range []string{"turned off", "No availability check", "may be failing"} {
		if strings.Contains(body, s) {
			t.Errorf("page has %q", s)
		}
	}

	notice := func(pg trackersPage, want string) {
		t.Helper()
		rec := httptest.NewRecorder()
		if err := srv.Renderer().Render(rec, http.StatusOK, "admin_trackers", pg); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("page lacks the notice %q", want)
		}
	}
	c := chrome{Chrome: ui.Chrome{IsAdmin: true}, Tab: "trackers", Tabs: tabs("trackers")}
	notice(buildTrackersPage(c, rows, TrackerCheck{Interval: 24 * time.Hour}, now), "MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false")
	notice(buildTrackersPage(c, rows[5:], tc, now), "No availability check has completed yet")
	notice(buildTrackersPage(c, rows[5:], tc, now), "tracker check warnings")
	stale := buildTrackersPage(c, rows, tc, now.Add(72*time.Hour))
	if stale.StaleSince != readAt(day) {
		t.Fatalf("stale since %q", stale.StaleSince)
	}
	notice(stale, "may be failing")
	if pg := buildTrackersPage(c, rows, TrackerCheck{Interval: 24 * time.Hour}, now.Add(72*time.Hour)); pg.StaleSince != "" {
		t.Fatal("a disabled check is not stale")
	}
}
